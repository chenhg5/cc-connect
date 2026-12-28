package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	cloudweb "github.com/chenhg5/cc-connect/platform/cloud-web"
	"github.com/gorilla/websocket"
)

type agyMidTurnInputSender interface {
	SendMidTurn(string, string, []core.ImageAttachment, []core.FileAttachment) error
}

func startAgyACPFixture(t *testing.T) core.AgentSession {
	t.Helper()
	return startAgyACPFixtureWithTimeout(t, 0)
}

func startAgyACPFixtureWithTimeout(t *testing.T, timeout time.Duration) core.AgentSession {
	t.Helper()
	a := &Agent{
		cmd: os.Args[0], cliExtraArgs: []string{"-test.run=^TestAgyACPHelperProcess$", "--"},
		workDir: t.TempDir(), model: "fixture-model", effort: "high", mode: "default", activeIdx: -1,
		timeout:   timeout,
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

func TestAgyACPCancelAfterStalledSupplementHasBoundedResult(t *testing.T) {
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
			timer, turnDeadline := acp.turnTimer, acp.turnDeadline
			acp.stateMu.Unlock()
			if timer != nil || !turnDeadline.IsZero() {
				t.Fatalf("settled predecessor armed unexpected turn timeout (timer=%v, deadline=%v)", timer != nil, turnDeadline)
			}
			break
		}
		acp.stateMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("original did not settle")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-result:
		t.Fatalf("stalled send resolved before reply or cancel: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	canceller, ok := s.(interface{ CancelTurn() error })
	if !ok {
		t.Fatal("missing cancellation")
	}
	if err := canceller.CancelTurn(); err != nil {
		t.Fatal(err)
	}
	acp.stateMu.Lock()
	remaining := time.Until(acp.turnDeadline)
	if acp.turnTimer == nil || remaining <= 0 || remaining > agyACPCancelSettlementTimeout {
		acp.stateMu.Unlock()
		t.Fatalf("CancelTurn did not arm bounded settlement timer: %v", remaining)
	}
	acp.armACPTurnTimeout(time.Millisecond)
	acp.stateMu.Unlock()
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
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("unexpected send result on timeout: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stalled send stayed blocked after settlement timeout")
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

func TestAgyACPNoDefaultTurnTimeoutWhenUnconfigured(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	acp := s.(*agyACPSession)
	acp.stateMu.Lock()
	hasTimer, deadline := acp.turnTimer != nil, acp.turnDeadline
	acp.stateMu.Unlock()
	if hasTimer || !deadline.IsZero() {
		t.Fatalf("unconfigured timeout armed unexpected turn timer (timer=%v, deadline=%v)", hasTimer, deadline)
	}
}

func TestAgyACPHandoverDoesNotTightenTurnDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "unconfigured", timeout: 0},
		{name: "explicit_timeout", timeout: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startAgyACPFixtureWithTimeout(t, tc.timeout)
			if err := s.Send("first", "", nil, nil); err != nil {
				t.Fatal(err)
			}
			nextAgyACPEvent(t, s, core.EventToolUse)
			acp := s.(*agyACPSession)
			acp.stateMu.Lock()
			initialDeadline := acp.turnDeadline
			acp.stateMu.Unlock()

			asyncSender, ok := s.(core.AsyncMidTurnInputSender)
			if !ok {
				t.Fatal("missing AsyncMidTurnInputSender capability")
			}
			done, err := asyncSender.StartMidTurn(context.Background(), "SECOND8767", "", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			nextAgyACPEvent(t, s, core.EventResult)

			acp.stateMu.Lock()
			afterTimer, afterDeadline := acp.turnTimer, acp.turnDeadline
			acp.stateMu.Unlock()
			if tc.timeout == 0 && (!initialDeadline.IsZero() || !afterDeadline.IsZero() || afterTimer != nil) {
				t.Fatalf("unconfigured turn armed deadline across handover: before=%v after=%v timer=%v", initialDeadline, afterDeadline, afterTimer != nil)
			}
			if tc.timeout > 0 && time.Until(initialDeadline) <= agyACPCancelSettlementTimeout {
				t.Fatalf("expected initial deadline > settlement timeout, got %v", time.Until(initialDeadline))
			}
		})
	}
}

func TestAgyACPExplicitTimeoutEnforcesBoundedResult(t *testing.T) {
	s := startAgyACPFixtureWithTimeout(t, 150*time.Millisecond)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	next := func() core.Event {
		t.Helper()
		select {
		case got := <-s.Events():
			return got
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for bounded timeout event")
			return core.Event{}
		}
	}
	var gotErr, gotRes bool
	for !gotErr || !gotRes {
		ev := next()
		switch ev.Type {
		case core.EventError:
			gotErr = true
			if ev.Error == nil || !strings.Contains(ev.Error.Error(), "timed out") {
				t.Fatalf("unexpected error event: %+v", ev)
			}
		case core.EventResult:
			gotRes = true
		}
	}
	if s.Alive() {
		t.Fatal("timed-out session stayed alive")
	}
}

func TestAgyACPDelayedRejectAfterPredecessorSettlement(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	asyncSender, ok := s.(core.AsyncMidTurnInputSender)
	if !ok {
		t.Fatal("missing AsyncMidTurnInputSender capability")
	}
	done, err := asyncSender.StartMidTurn(context.Background(), "refuse-delayed", "", nil, nil)
	if err != nil {
		t.Fatalf("StartMidTurn failed synchronously: %v", err)
	}
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for delayed reject")
	}
	if err == nil || !strings.Contains(err.Error(), "input rejected") {
		t.Fatalf("expected input rejected error after predecessor settlement, got %v", err)
	}
	var gotText string
	var gotErr error
	var gotResult bool
	for !gotResult {
		ev := nextAgyACPEventAny(t, s)
		switch ev.Type {
		case core.EventText:
			gotText += ev.Content
		case core.EventError:
			gotErr = ev.Error
		case core.EventResult:
			gotResult = true
		}
	}
	if gotText != "FIRST8767" {
		t.Fatalf("gotText = %q, want FIRST8767", gotText)
	}
	if gotErr != nil {
		t.Fatalf("unexpected EventError on original turn: %v", gotErr)
	}
}

func TestAgyACPConcurrentRejectDuringPeerUpdateDoesNotPoisonTurn(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()

	handoverAccepted := make(chan error, 1)
	handoverRejected := make(chan error, 1)
	s.stateMu.Lock()
	s.prompts["1"] = &agyACPPrompt{}
	s.prompts["2"] = &agyACPPrompt{handover: handoverAccepted}
	s.prompts["3"] = &agyACPPrompt{handover: handoverRejected}
	s.stateMu.Unlock()

	updateRaw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "peer update"}},
		},
	})
	s.dispatchACP(updateRaw)

	select {
	case err := <-handoverRejected:
		t.Fatalf("session/update resolved prompt 3 prematurely: %v", err)
	default:
	}

	rejectRaw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"error":   map[string]any{"code": -32603, "message": "input rejected"},
	})
	s.dispatchACP(rejectRaw)

	if err := <-handoverRejected; err == nil || !strings.Contains(err.Error(), "input rejected") {
		t.Fatalf("prompt 3 reject = %v", err)
	}

	okRaw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(okRaw)
	acceptRaw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(acceptRaw)

	if err := <-handoverAccepted; err != nil {
		t.Fatalf("prompt 2 accepted handover failed: %v", err)
	}
	events := drainACPEvents(s.events)
	for _, ev := range events {
		if ev.Type == core.EventError {
			t.Fatalf("unexpected EventError poisoned healthy turn: %+v", ev)
		}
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
	var writeMu sync.Mutex
	write := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = encoder.Encode(v)
	}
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
	approveFlood := false
	many, reverse, cancelCurrent := false, false, false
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
			if text == "natural-rollover-turn1" {
				reqID := append(json.RawMessage(nil), request.ID...)
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-1", "name": "run_command", "title": "sleep", "status": "in_progress"})
				go func() {
					for {
						if _, err := os.Stat("finish_turn1"); err == nil {
							update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ROLLOVER_TURN1_OK"}})
							end(reqID, 100, 200, 10)
							return
						}
						time.Sleep(2 * time.Millisecond)
					}
				}()
				continue
			} else if text == "natural-rollover-turn2" {
				reqID := append(json.RawMessage(nil), request.ID...)
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-turn2", "name": "turn2_tool", "title": "turn2_tool", "status": "in_progress"})
				go func() {
					for {
						if _, err := os.Stat("finish_turn2"); err == nil {
							update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ROLLOVER_TURN2_OK"}})
							end(reqID, 40, 40, 7)
							return
						}
						time.Sleep(2 * time.Millisecond)
					}
				}()
				continue
			} else if text == "refuse-late" || text == "refuse-delayed" || text == "stall-late" {
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "FIRST8767"}})
				end(first, 100, 200, 10)
				if text == "refuse-delayed" {
					go func(reqID json.RawMessage) {
						time.Sleep(300 * time.Millisecond)
						write(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32603, "message": "input rejected"}})
					}(append(json.RawMessage(nil), request.ID...))
				}
				if text == "refuse-late" {
					write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32603, "message": "input rejected"}})
				}
			} else if text == "handover-permission" {
				current = request.ID
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "FIRST8767"}})
				end(first, 100, 200, 10)
				write(map[string]any{"jsonrpc": "2.0", "id": "permission-handover", "method": "session/request_permission", "params": map[string]any{"sessionId": "fixture-session", "toolCall": map[string]any{"name": "run_command", "title": "deploy", "rawInput": map[string]any{"CommandLine": "echo approved"}}, "options": []any{map[string]any{"optionId": "yes", "kind": "allow_once"}, map[string]any{"optionId": "no", "kind": "reject_once"}}}})
			} else if text == "stall-cancelable" {
				current = request.ID
				cancelCurrent = true
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "FIRST8767"}})
				end(first, 100, 200, 10)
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
				if text == "flood-inbound-requests-keep-stdout-open" {
					pad := strings.Repeat("a", 1500)
					for i := 0; i < 160; i++ {
						write(map[string]any{"jsonrpc": "2.0", "id": fmt.Sprintf("flood-%04d-%s", i, pad), "method": "fs/read_text_file", "params": map[string]any{"path": "/tmp/x"}})
					}
					select {}
				}
				if text == "block-stdin-keep-stdout-open" {
					select {}
				}
				if strings.HasPrefix(text, "block-stdin-then-permission:") {
					triggerPath := strings.TrimPrefix(text, "block-stdin-then-permission:")
					go func() {
						deadline := time.Now().Add(15 * time.Second)
						for time.Now().Before(deadline) {
							if _, err := os.Stat(triggerPath); err == nil {
								write(map[string]any{
									"jsonrpc": "2.0",
									"id":      "perm-stuck",
									"method":  "session/request_permission",
									"params": map[string]any{
										"sessionId": "fixture-session",
										"toolCall": map[string]any{
											"name":     "run_command",
											"title":    "stuck perm",
											"rawInput": map[string]any{"CommandLine": "stuck perm"},
										},
										"options": []any{
											map[string]any{"optionId": "yes", "kind": "allow_once"},
											map[string]any{"optionId": "no", "kind": "reject_once"},
										},
									},
								})
								return
							}
							time.Sleep(10 * time.Millisecond)
						}
					}()
					select {}
				}
				if text == "approve-all-flood-events-block-stdin" {
					first = request.ID
					waitPermission = true
					approveFlood = true
					write(map[string]any{"jsonrpc": "2.0", "id": "permission-approve-1", "method": "session/request_permission", "params": map[string]any{"sessionId": "fixture-session", "toolCall": map[string]any{"name": "run_command", "title": "allow all test", "rawInput": map[string]any{"CommandLine": "allow all test"}}, "options": []any{map[string]any{"optionId": "yes", "kind": "allow_once"}, map[string]any{"optionId": "no", "kind": "reject_once"}}}})
					continue
				}
				if text == "inbound-requests-then-close-stdout" {
					write(map[string]any{"jsonrpc": "2.0", "id": "srv-unsup-1", "method": "fs/read_text_file", "params": map[string]any{"path": "/tmp/x"}})
					write(map[string]any{"jsonrpc": "2.0", "id": "srv-perm-foreign", "method": "session/request_permission", "params": map[string]any{"sessionId": "foreign-session", "toolCall": map[string]any{"name": "run_command"}, "options": []any{map[string]any{"optionId": "no", "kind": "reject_once"}}}})
					time.Sleep(300 * time.Millisecond)
					_ = os.Stdout.Close()
					time.Sleep(30 * time.Second)
					os.Exit(0)
				}
				if text == "block-stdin-then-close-stdout" {
					time.Sleep(150 * time.Millisecond)
					_ = os.Stdout.Close()
					time.Sleep(30 * time.Second)
					os.Exit(0)
				}
				if text == "close-stdout-stay-alive" {
					_ = os.Stdout.Close()
					time.Sleep(30 * time.Second)
					os.Exit(0)
				}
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
			if string(request.ID) == `"permission-approve-1"` && approveFlood {
				write(map[string]any{"jsonrpc": "2.0", "id": "permission-approve-2", "method": "session/request_permission", "params": map[string]any{"sessionId": "fixture-session", "toolCall": map[string]any{"name": "run_command", "title": "flood wedge", "rawInput": map[string]any{"CommandLine": "flood wedge"}}, "options": []any{map[string]any{"optionId": "yes", "kind": "allow_once"}, map[string]any{"optionId": "no", "kind": "reject_once"}}}})
				go func() {
					for i := 0; i < 80; i++ {
						update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": fmt.Sprintf("flood-evt-%d", i), "name": "run_command", "status": "in_progress"})
					}
				}()
			} else if string(request.ID) == `"permission-approve-2"` && approveFlood {
				// Leave stdout open without completing.
			} else if string(request.ID) == `"permission-1"` {
				end(first, 100, 200, 10)
			} else if string(request.ID) == `"permission-handover"` {
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "APPROVED8767"}})
				end(current, 40, 40, 7)
				first = nil
				current = nil
			}
		case "session/cancel":
			if cancelCurrent && len(current) > 0 {
				respond(current, map[string]any{"stopReason": "cancelled", "usage": map[string]any{"inputTokens": 5, "cachedReadTokens": 0, "outputTokens": 0}})
				first = nil
				current = nil
				cancelCurrent = false
			} else {
				end(first, 100, 200, 10)
			}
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
		idleTools:          make(map[string]struct{}),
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
		case ev, ok := <-ch:
			if !ok {
				return out
			}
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

type agyACPRecordingWriteCloser struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *agyACPRecordingWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *agyACPRecordingWriteCloser) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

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
	s.permMu.Lock()
	remaining := len(s.permissions)
	s.permMu.Unlock()
	if remaining != 0 {
		t.Fatalf("foreground claim left %d stale permissions pending", remaining)
	}
	cancelled := false
	deadline := time.Now().Add(time.Second)
	for !cancelled && time.Now().Before(deadline) {
		for _, message := range agyACPRecordedMessages(t, recorder) {
			if message["id"] != "permission-idle" {
				continue
			}
			result, _ := message["result"].(map[string]any)
			outcome, _ := result["outcome"].(map[string]any)
			if outcome["outcome"] == "cancelled" {
				cancelled = true
				break
			}
		}
		if !cancelled {
			time.Sleep(time.Millisecond)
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

type trackingAgyAgent struct {
	*Agent
	mu      sync.Mutex
	session *agyACPSession
	wrap    func(*agyACPSession) core.AgentSession
}

func (a *trackingAgyAgent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	s, err := a.Agent.StartSession(ctx, sessionID)
	if err == nil {
		if acp, ok := s.(*agyACPSession); ok {
			a.mu.Lock()
			a.session = acp
			wrap := a.wrap
			a.mu.Unlock()
			if wrap != nil {
				return wrap(acp), nil
			}
		}
	}
	return s, err
}

func (a *trackingAgyAgent) activeSession() *agyACPSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}

type agyCloudWebHarness struct {
	engine       *core.Engine
	agent        *trackingAgyAgent
	conns        *atomic.Int32
	sessionKey   string
	send         func(any)
	stopAsync    func()
	waitReply    func(substr string, timeout time.Duration) string
	waitAnyReply func(substrs []string, timeout time.Duration) string
	replies      func() []string
}

func startAgyCloudWebHarness(t *testing.T) *agyCloudWebHarness {
	return startAgyCloudWebHarnessWithWrap(t, nil)
}

func startAgyCloudWebHarnessWithWrap(t *testing.T, wrap func(*agyACPSession) core.AgentSession) *agyCloudWebHarness {
	t.Helper()
	var writeMu sync.Mutex
	var activeConn *websocket.Conn
	var connCount atomic.Int32
	outbound := make(chan map[string]any, 128)
	wsReady := make(chan struct{})
	var readyOnce sync.Once

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		connCount.Add(1)

		_, regRaw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var reg map[string]any
		if json.Unmarshal(regRaw, &reg) != nil || reg["type"] != "register" {
			return
		}
		writeMu.Lock()
		activeConn = conn
		err = conn.WriteJSON(map[string]any{
			"type":         "register_ack",
			"ok":           true,
			"capabilities": []string{"text", "reconstruct_reply"},
		})
		writeMu.Unlock()
		if err != nil {
			return
		}
		readyOnce.Do(func() { close(wsReady) })

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				outbound <- msg
			}
		}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	p, err := cloudweb.New(map[string]any{
		"token":     "test-token",
		"transport": "websocket",
		"ws_url":    wsURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	ag := &trackingAgyAgent{
		Agent: &Agent{
			cmd:          os.Args[0],
			cliExtraArgs: []string{"-test.run=^TestAgyACPHelperProcess$", "--"},
			workDir:      t.TempDir(),
			model:        "fixture-model",
			effort:       "high",
			mode:         "default",
			activeIdx:    -1,
			configEnv:    []string{"CC_AGY_ACP_FIXTURE=1"},
		},
		wrap: wrap,
	}
	e := core.NewEngine("acp-cloudweb-test", ag, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	select {
	case <-wsReady:
	case <-time.After(5 * time.Second):
		t.Fatal("cloud-web websocket did not become ready")
	}

	var seenMu sync.Mutex
	var seenReplies []string
	waitAnyReply := func(substrs []string, timeout time.Duration) string {
		t.Helper()
		match := func(content string) bool {
			for _, substr := range substrs {
				if strings.Contains(content, substr) {
					return true
				}
			}
			return false
		}
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		for {
			seenMu.Lock()
			for _, content := range seenReplies {
				if match(content) {
					seenMu.Unlock()
					return content
				}
			}
			seenMu.Unlock()
			select {
			case msg := <-outbound:
				if msg["type"] == "reply" {
					if content, ok := msg["content"].(string); ok {
						seenMu.Lock()
						seenReplies = append(seenReplies, content)
						seenMu.Unlock()
						if match(content) {
							return content
						}
					}
				}
			case <-deadline.C:
				seenMu.Lock()
				snapshot := append([]string(nil), seenReplies...)
				seenMu.Unlock()
				t.Fatalf("timed out waiting for reply containing any of %v; seen replies=%v", substrs, snapshot)
				return ""
			}
		}
	}
	waitReply := func(substr string, timeout time.Duration) string {
		t.Helper()
		return waitAnyReply([]string{substr}, timeout)
	}

	const sessionKey = "cloud_web:chat1:user1"
	var msgSeq atomic.Int64
	send := func(payload any) {
		t.Helper()
		if frame, ok := payload.(map[string]any); ok {
			if _, exists := frame["session_key"]; !exists {
				frame["session_key"] = sessionKey
			}
			if frame["type"] == "message" {
				if _, exists := frame["msg_id"]; !exists {
					frame["msg_id"] = fmt.Sprintf("ws-msg-%d", msgSeq.Add(1))
				}
				if _, exists := frame["user_id"]; !exists {
					frame["user_id"] = "user1"
				}
				if _, exists := frame["reply_ctx"]; !exists {
					frame["reply_ctx"] = "turn-ctx"
				}
			}
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if activeConn == nil {
			t.Fatal("missing active websocket connection")
		}
		if err := activeConn.WriteJSON(payload); err != nil {
			t.Fatalf("ws WriteJSON failed: %v", err)
		}
	}
	stopAsync := func() {
		t.Helper()
		reconstructor, ok := p.(interface{ ReconstructReplyCtx(string) (any, error) })
		if !ok {
			t.Fatalf("cloudweb platform does not implement ReconstructReplyCtx")
		}
		rc, err := reconstructor.ReconstructReplyCtx(sessionKey)
		if err != nil {
			t.Fatalf("ReconstructReplyCtx: %v", err)
		}
		go e.ReceiveMessage(p, &core.Message{
			SessionKey: sessionKey,
			Platform:   "cloud_web",
			UserID:     "user1",
			Content:    "/stop",
			ReplyCtx:   rc,
		})
	}

	return &agyCloudWebHarness{
		engine:       e,
		agent:        ag,
		conns:        &connCount,
		sessionKey:   sessionKey,
		send:         send,
		stopAsync:    stopAsync,
		waitReply:    waitReply,
		waitAnyReply: waitAnyReply,
		replies: func() []string {
			seenMu.Lock()
			defer seenMu.Unlock()
			return append([]string(nil), seenReplies...)
		},
	}
}

func waitActiveAgyACPSession(t *testing.T, ag *trackingAgyAgent, wantPrompts int, timeout time.Duration) *agyACPSession {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if acp := ag.activeSession(); acp != nil {
			acp.stateMu.Lock()
			n := len(acp.prompts)
			ready := acp.ready
			acp.stateMu.Unlock()
			if ready && (wantPrompts < 0 || n == wantPrompts) {
				return acp
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for active ACP session (wantPrompts=%d)", wantPrompts)
	return nil
}

func TestAgyACPCloudWebSameConnPsHandoverPermissionApproval(t *testing.T) {
	for _, approveMode := range []string{"text_allow", "card_action_perm_allow"} {
		t.Run(approveMode, func(t *testing.T) {
			h := startAgyCloudWebHarness(t)

			h.send(map[string]any{"type": "message", "content": "first"})
			h.waitReply("run_command", 5*time.Second)

			h.send(map[string]any{"type": "message", "content": "/ps handover-permission"})
			h.waitReply("echo approved", 5*time.Second)

			if approveMode == "text_allow" {
				h.send(map[string]any{"type": "message", "content": "allow"})
			} else {
				h.send(map[string]any{
					"type":        "card_action",
					"user_id":     "user1",
					"session_key": h.sessionKey,
					"action":      "perm:allow",
					"reply_ctx":   "turn-ctx",
				})
			}

			h.waitReply("APPROVED8767", 5*time.Second)
			if got := h.conns.Load(); got != 1 {
				t.Fatalf("ws connections = %d, want 1", got)
			}
			for _, r := range h.replies() {
				if strings.Contains(r, "timed out") {
					t.Fatalf("unexpected timeout reply: %q", r)
				}
			}

			h.send(map[string]any{"type": "message", "content": "alive"})
			h.waitReply("ALIVE8767", 5*time.Second)
		})
	}
}

func TestAgyACPCloudWebSameConnPsStalledHandoverCanStop(t *testing.T) {
	t.Run("cancelable", func(t *testing.T) {
		h := startAgyCloudWebHarness(t)

		h.send(map[string]any{"type": "message", "content": "first"})
		acp := waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
		h.waitReply("run_command", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "/ps stall-cancelable"})

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			acp.stateMu.Lock()
			settled := acp.usage.InputTokens == 100 && len(acp.prompts) == 1 && acp.turnTimer == nil && acp.turnDeadline.IsZero()
			acp.stateMu.Unlock()
			if settled {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		acp.stateMu.Lock()
		if acp.usage.InputTokens != 100 || acp.turnTimer != nil || !acp.turnDeadline.IsZero() {
			acp.stateMu.Unlock()
			t.Fatalf("predecessor did not settle cleanly without turn timer")
		}
		acp.stateMu.Unlock()

		h.send(map[string]any{"type": "message", "content": "/stop"})
		h.waitReply("Execution stopped", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "alive"})
		h.waitReply("ALIVE8767", 5*time.Second)
		if got := h.conns.Load(); got != 1 {
			t.Fatalf("ws connections = %d, want 1", got)
		}
	})

	t.Run("wedged_timeout", func(t *testing.T) {
		origTimeout := agyACPCancelSettlementTimeout
		agyACPCancelSettlementTimeout = 150 * time.Millisecond
		t.Cleanup(func() { agyACPCancelSettlementTimeout = origTimeout })

		h := startAgyCloudWebHarness(t)

		h.send(map[string]any{"type": "message", "content": "first"})
		acp := waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
		h.waitReply("run_command", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "/ps stall-late"})

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			acp.stateMu.Lock()
			settled := acp.usage.InputTokens == 100 && len(acp.prompts) == 1 && acp.turnTimer == nil && acp.turnDeadline.IsZero()
			acp.stateMu.Unlock()
			if settled {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		h.send(map[string]any{"type": "message", "content": "/stop"})
		h.waitReply("Execution stopped", 5*time.Second)

		time.Sleep(300 * time.Millisecond)
		if acp.Alive() {
			t.Fatal("wedged ACP session stayed alive past CancelTurn settlement timeout")
		}
		for _, r := range h.replies() {
			if strings.Contains(r, "added to current task") || strings.Contains(r, "Failed to send message") {
				t.Fatalf("stopped stalled /ps must not emit delayed notice: %v", h.replies())
			}
		}
		if got := h.conns.Load(); got != 1 {
			t.Fatalf("ws connections = %d, want 1", got)
		}
	})
}

func TestAgyACPReadEOFWhileChildStaysAliveSettlesImmediately(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("close-stdout-stay-alive", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)

	deadline := time.After(2 * time.Second)
	var gotErr, gotRes bool
	for !gotErr || !gotRes {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventError:
				if ev.Error == nil || !strings.Contains(ev.Error.Error(), "stream closed") {
					t.Fatalf("unexpected error event: %+v", ev)
				}
				gotErr = true
			case core.EventResult:
				if !ev.Done || ev.Metadata["agy_usage_incomplete"] != true {
					t.Fatalf("unexpected result event: %+v", ev)
				}
				gotRes = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for immediate EOF settlement while child lingered (gotErr=%v gotRes=%v)", gotErr, gotRes)
		}
	}
	if s.Alive() {
		t.Fatal("expected Alive() == false immediately after stdout closed")
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close stalled waiting for lingering child after stdout EOF")
	}
}

func TestAgyACPReadEOFUnblocksBlockedStdinWrite(t *testing.T) {
	s := startAgyACPFixture(t)
	async, ok := s.(core.AsyncMidTurnInputSender)
	if !ok {
		t.Fatal("expected AsyncMidTurnInputSender on agy ACP session")
	}
	if err := s.Send("block-stdin-then-close-stdout", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)

	writeDone := make(chan error, 1)
	go func() {
		_, err := async.StartMidTurn(context.Background(), strings.Repeat("x", 512*1024), "", nil, nil)
		writeDone <- err
	}()

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected blocked StartMidTurn write to fail after stdout EOF")
		}
		if !errors.Is(err, core.ErrMidTurnDeliveryUncertain) {
			t.Fatalf("expected ErrMidTurnDeliveryUncertain for partial/blocked write after EOF, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked StartMidTurn stdin write did not unblock after stdout EOF")
	}

	deadline := time.After(2 * time.Second)
	var gotErr, gotRes bool
	for !gotErr || !gotRes {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventError:
				if ev.Error == nil || !strings.Contains(ev.Error.Error(), "stream closed") {
					t.Fatalf("unexpected error event: %+v", ev)
				}
				gotErr = true
			case core.EventResult:
				if !ev.Done || ev.Metadata["agy_usage_incomplete"] != true {
					t.Fatalf("unexpected result event: %+v", ev)
				}
				gotRes = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for EOF settlement after blocked stdin write (gotErr=%v gotRes=%v)", gotErr, gotRes)
		}
	}
	if s.Alive() {
		t.Fatal("expected Alive() == false after stdout closed")
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close stalled waiting for child after stdout EOF with blocked stdin write")
	}
}

type blockingCancelAgySession struct {
	*agyACPSession
	atCancel      chan struct{}
	releaseCancel chan struct{}
	cancelOnce    sync.Once
}

func (s *blockingCancelAgySession) CancelTurn() error {
	s.cancelOnce.Do(func() {
		close(s.atCancel)
		<-s.releaseCancel
	})
	return s.agyACPSession.CancelTurn()
}

func TestAgyACPCloudWebSameConnPsDuringCancelTurnRejected(t *testing.T) {
	atCancel := make(chan struct{})
	releaseCancel := make(chan struct{})
	h := startAgyCloudWebHarnessWithWrap(t, func(acp *agyACPSession) core.AgentSession {
		return &blockingCancelAgySession{
			agyACPSession: acp,
			atCancel:      atCancel,
			releaseCancel: releaseCancel,
		}
	})

	h.send(map[string]any{"type": "message", "content": "first"})
	_ = waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
	h.waitReply("run_command", 5*time.Second)

	h.stopAsync()
	select {
	case <-atCancel:
	case <-time.After(5 * time.Second):
		t.Fatal("/stop did not enter CancelTurn")
	}

	h.send(map[string]any{"type": "message", "content": "/ps late during cancel"})
	h.waitReply("No task is currently running.", 5*time.Second)

	close(releaseCancel)
	h.waitReply("Execution stopped", 5*time.Second)

	for _, r := range h.replies() {
		if strings.Contains(r, "P.S. delivered") {
			t.Fatalf("/ps during CancelTurn must not succeed: %v", h.replies())
		}
	}
	h.send(map[string]any{"type": "message", "content": "alive"})
	h.waitReply("ALIVE8767", 5*time.Second)
	if got := h.conns.Load(); got != 1 {
		t.Fatalf("ws connections = %d, want 1", got)
	}

	t.Run("idle_normal_message_rejected_during_cancel_turn", func(t *testing.T) {
		atIdleCancel := make(chan struct{})
		releaseIdleCancel := make(chan struct{})
		h2 := startAgyCloudWebHarnessWithWrap(t, func(acp *agyACPSession) core.AgentSession {
			return &blockingCancelAgySession{
				agyACPSession: acp,
				atCancel:      atIdleCancel,
				releaseCancel: releaseIdleCancel,
			}
		})

		h2.send(map[string]any{"type": "message", "content": "alive"})
		h2.waitReply("ALIVE8767", 5*time.Second)

		h2.stopAsync()
		select {
		case <-atIdleCancel:
		case <-time.After(5 * time.Second):
			t.Fatal("/stop did not enter CancelTurn on idle session")
		}

		h2.send(map[string]any{"type": "message", "content": "normal while canceling"})
		h2.waitReply("Previous request still processing", 5*time.Second)

		close(releaseIdleCancel)
		h2.waitReply("Execution stopped", 5*time.Second)

		h2.send(map[string]any{"type": "message", "content": "alive"})
		h2.waitReply("ALIVE8767", 5*time.Second)
		if got := h2.conns.Load(); got != 1 {
			t.Fatalf("ws connections = %d, want 1", got)
		}
	})
}

type blockingFailWriteCloser struct {
	mu       sync.Mutex
	calls    int
	failCall int
	entered  chan struct{}
	release  chan struct{}
	failErr  error
}

func (w *blockingFailWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.calls++
	call := w.calls
	w.mu.Unlock()
	if call == w.failCall {
		close(w.entered)
		<-w.release
		return 0, w.failErr
	}
	return 0, errors.New("broken pipe")
}

func (w *blockingFailWriteCloser) Close() error { return nil }

func TestAgyACPMidTurnZeroByteWriteFailureAfterOriginalEndsFinishesTurn(t *testing.T) {
	t.Run("mid_turn_zero_byte_failure_after_original_ends_finishes_turn", func(t *testing.T) {
		s := newUnitAgyACPSession()
		defer s.cancel()

		w := &blockingFailWriteCloser{
			failCall: 1,
			entered:  make(chan struct{}),
			release:  make(chan struct{}),
			failErr:  errors.New("broken pipe"),
		}
		s.stdin = w

		s.stateMu.Lock()
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)
		s.prompts["1"] = &agyACPPrompt{}
		s.nextID = 1
		s.stateMu.Unlock()

		startErrCh := make(chan error, 1)
		go func() {
			_, err := s.StartMidTurn(context.Background(), "mid-B-zero-byte-fail", "", nil, nil)
			startErrCh <- err
		}()

		select {
		case <-w.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("StartMidTurn write did not enter stdin.Write")
		}

		respA, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"stopReason": "end_turn"},
		})
		s.dispatchACP(respA)

		if evs := drainACPEvents(s.events); len(evs) != 0 {
			t.Fatalf("expected no EventResult while prompt B still in map, got %+v", evs)
		}

		close(w.release)
		select {
		case err := <-startErrCh:
			if err == nil || !strings.Contains(err.Error(), "broken pipe") {
				t.Fatalf("expected raw broken pipe error, got %v", err)
			}
			if errors.Is(err, core.ErrMidTurnDeliveryUncertain) {
				t.Fatalf("0-byte write failure must not be wrapped as ErrMidTurnDeliveryUncertain: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked StartMidTurn write did not return")
		}

		select {
		case ev := <-s.Events():
			if ev.Type != core.EventResult || !ev.Done {
				t.Fatalf("expected final EventResult after last failing mid-turn prompt removed, got %+v", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for EventResult after mid-turn 0-byte write failure removed last prompt")
		}
	})

	t.Run("unwritten_primary_zero_byte_failure_rejects_mid_turn_and_does_not_finish_turn", func(t *testing.T) {
		s := newUnitAgyACPSession()
		defer s.cancel()

		w := &blockingFailWriteCloser{
			failCall: 1,
			entered:  make(chan struct{}),
			release:  make(chan struct{}),
			failErr:  errors.New("broken pipe"),
		}
		s.stdin = w

		sendErrCh := make(chan error, 1)
		go func() {
			sendErrCh <- s.Send("orig-zero-byte-fail", "", nil, nil)
		}()

		select {
		case <-w.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("Send write did not enter stdin.Write")
		}

		if _, err := s.StartMidTurn(context.Background(), "mid-zero-byte-fail", "", nil, nil); err == nil {
			t.Fatal("expected StartMidTurn to be rejected before primary prompt wrote to stdin")
		}
		s.stateMu.Lock()
		n := len(s.prompts)
		s.stateMu.Unlock()
		if n != 1 {
			t.Fatalf("expected only primary prompt registered before unblocking writes, got %d", n)
		}

		close(w.release)
		select {
		case err := <-sendErrCh:
			if err == nil || !strings.Contains(err.Error(), "broken pipe") {
				t.Fatalf("expected raw broken pipe error, got %v", err)
			}
			if errors.Is(err, core.ErrMidTurnDeliveryUncertain) {
				t.Fatalf("0-byte write failure must not be wrapped as ErrMidTurnDeliveryUncertain: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("primary failing write did not return")
		}

		s.stateMu.Lock()
		remaining := len(s.prompts)
		s.stateMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected 0 remaining prompts after primary 0-byte write failure, got %d", remaining)
		}
		if evs := drainACPEvents(s.events); len(evs) != 0 {
			t.Fatalf("expected no EventResult when original prompt never completed, got %+v", evs)
		}
	})

	t.Run("concurrent_mid_turn_zero_byte_failures_with_open_primary_do_not_finish_turn", func(t *testing.T) {
		s := newUnitAgyACPSession()
		defer s.cancel()

		s.stateMu.Lock()
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)
		s.prompts["1"] = &agyACPPrompt{}
		s.nextID = 1
		s.stateMu.Unlock()

		w := &blockingFailWriteCloser{
			failCall: 1,
			entered:  make(chan struct{}),
			release:  make(chan struct{}),
			failErr:  errors.New("broken pipe"),
		}
		s.stdin = w

		midErrCh1 := make(chan error, 1)
		go func() {
			_, err := s.StartMidTurn(context.Background(), "mid-zero-byte-fail-1", "", nil, nil)
			midErrCh1 <- err
		}()

		select {
		case <-w.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first StartMidTurn write did not enter stdin.Write")
		}

		midErrCh2 := make(chan error, 1)
		go func() {
			_, err := s.StartMidTurn(context.Background(), "mid-zero-byte-fail-2", "", nil, nil)
			midErrCh2 <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.stateMu.Lock()
			n := len(s.prompts)
			s.stateMu.Unlock()
			if n == 3 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		s.stateMu.Lock()
		n := len(s.prompts)
		s.stateMu.Unlock()
		if n != 3 {
			t.Fatalf("expected open primary and both mid-turn prompts registered before unblocking writes, got %d", n)
		}

		close(w.release)
		for _, ch := range []chan error{midErrCh1, midErrCh2} {
			select {
			case err := <-ch:
				if err == nil || !strings.Contains(err.Error(), "broken pipe") {
					t.Fatalf("expected raw broken pipe error, got %v", err)
				}
				if errors.Is(err, core.ErrMidTurnDeliveryUncertain) {
					t.Fatalf("0-byte write failure must not be wrapped as ErrMidTurnDeliveryUncertain: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("concurrent failing mid-turn write did not return")
			}
		}

		s.stateMu.Lock()
		remaining := len(s.prompts)
		s.stateMu.Unlock()
		if remaining != 1 {
			t.Fatalf("expected open primary prompt to remain registered, got %d prompts", remaining)
		}
		if evs := drainACPEvents(s.events); len(evs) != 0 {
			t.Fatalf("expected no EventResult while primary prompt remains open, got %+v", evs)
		}
	})
}

func TestAgyACPReadLoopNotBlockedByInboundRequestsBeforeEOF(t *testing.T) {
	s := startAgyACPFixture(t)
	async, ok := s.(core.AsyncMidTurnInputSender)
	if !ok {
		t.Fatal("expected AsyncMidTurnInputSender on agy ACP session")
	}
	if err := s.Send("inbound-requests-then-close-stdout", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)

	writeDone := make(chan error, 1)
	go func() {
		_, err := async.StartMidTurn(context.Background(), strings.Repeat("x", 512*1024), "", nil, nil)
		writeDone <- err
	}()

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected blocked StartMidTurn write to fail after stdout EOF")
		}
		if !errors.Is(err, core.ErrMidTurnDeliveryUncertain) {
			t.Fatalf("expected ErrMidTurnDeliveryUncertain for blocked write unblocked on EOF, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read loop stalled on inbound requests instead of reaching EOF and closing stdin")
	}

	deadline := time.After(3 * time.Second)
	var gotErr, gotRes bool
	for !gotErr || !gotRes {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventError:
				if ev.Error == nil || !strings.Contains(ev.Error.Error(), "stream closed") {
					t.Fatalf("unexpected error event: %+v", ev)
				}
				gotErr = true
			case core.EventResult:
				if !ev.Done || ev.Metadata["agy_usage_incomplete"] != true {
					t.Fatalf("unexpected result event: %+v", ev)
				}
				gotRes = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for EOF settlement (gotErr=%v gotRes=%v)", gotErr, gotRes)
		}
	}
	if s.Alive() {
		t.Fatal("expected Alive() == false after stdout closed")
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close stalled waiting for child/reply writer after EOF")
	}
}

type recordingNopWriteCloser struct {
	mu     sync.Mutex
	closed bool
	lines  []string
}

func (w *recordingNopWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	for _, line := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		if line != "" {
			w.lines = append(w.lines, line)
		}
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *recordingNopWriteCloser) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

func (w *recordingNopWriteCloser) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *recordingNopWriteCloser) snapshotLines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.lines...)
}

func TestAgyACPInboundReplyQueueOverflowTerminatesTransportWhileStdoutOpen(t *testing.T) {
	t.Run("unit_paused_consumer_65_requests_settles_and_closes", func(t *testing.T) {
		s := newUnitAgyACPSession()
		defer s.cancel()

		s.asyncReplies = make(chan any, agyACPAsyncReplyQueueCap)
		w := &recordingNopWriteCloser{}
		s.stdin = w
		s.stateMu.Lock()
		s.prompts["1"] = &agyACPPrompt{}
		s.stateMu.Unlock()

		for i := 0; i < agyACPAsyncReplyQueueCap+1; i++ {
			line, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      fmt.Sprintf("req-%d", i),
				"method":  "fs/read_text_file",
				"params":  map[string]any{},
			})
			s.dispatchACP(line)
		}

		if s.Alive() {
			t.Fatal("expected Alive() == false after reply queue overflow")
		}
		if !w.isClosed() {
			t.Fatal("expected stdin closed after reply queue overflow")
		}
		select {
		case <-s.ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("expected session context canceled after reply queue overflow")
		}

		var gotErr, gotRes bool
		deadline := time.After(2 * time.Second)
		for !gotErr || !gotRes {
			select {
			case ev := <-s.Events():
				switch ev.Type {
				case core.EventError:
					if ev.Error == nil || !strings.Contains(ev.Error.Error(), "reply queue overflow") {
						t.Fatalf("unexpected error event: %+v", ev)
					}
					gotErr = true
				case core.EventResult:
					if !ev.Done || ev.Metadata["agy_usage_incomplete"] != true {
						t.Fatalf("unexpected result event: %+v", ev)
					}
					gotRes = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for overflow settlement (gotErr=%v gotRes=%v)", gotErr, gotRes)
			}
		}
	})

	t.Run("subprocess_stdout_open_flood_terminates_and_settles", func(t *testing.T) {
		s := startAgyACPFixture(t)
		if err := s.Send("flood-inbound-requests-keep-stdout-open", "", nil, nil); err != nil {
			t.Fatal(err)
		}

		var gotErr, gotRes bool
		deadline := time.After(5 * time.Second)
		for !gotErr || !gotRes {
			select {
			case ev := <-s.Events():
				switch ev.Type {
				case core.EventError:
					if ev.Error == nil || !strings.Contains(ev.Error.Error(), "reply queue overflow") {
						t.Fatalf("unexpected error event: %+v", ev)
					}
					gotErr = true
				case core.EventResult:
					if !ev.Done || ev.Metadata["agy_usage_incomplete"] != true {
						t.Fatalf("unexpected result event: %+v", ev)
					}
					gotRes = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for stdout-open flood settlement (gotErr=%v gotRes=%v)", gotErr, gotRes)
			}
		}

		if s.Alive() {
			t.Fatal("expected Alive() == false after stdout-open flood overflow")
		}
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close stalled on stdout-open process after overflow")
		}
	})
}

type notifyLargeWriteCloser struct {
	io.WriteCloser
	entered chan struct{}
	once    sync.Once
}

func (w *notifyLargeWriteCloser) Write(p []byte) (int, error) {
	if len(p) > 32*1024 {
		w.once.Do(func() { close(w.entered) })
	}
	return w.WriteCloser.Write(p)
}

func TestAgyACPCloudWebSameConnBlockedStdinWriteCanStopWhileStdoutOpen(t *testing.T) {
	enteredWrite := make(chan struct{})
	var sessionCount atomic.Int32
	h := startAgyCloudWebHarnessWithWrap(t, func(acp *agyACPSession) core.AgentSession {
		if sessionCount.Add(1) == 1 {
			acp.stdin = &notifyLargeWriteCloser{
				WriteCloser: acp.stdin,
				entered:     enteredWrite,
			}
		}
		return acp
	})

	h.send(map[string]any{"type": "message", "content": "block-stdin-keep-stdout-open"})
	_ = waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
	h.waitReply("run_command", 5*time.Second)

	h.send(map[string]any{"type": "message", "content": "/ps " + strings.Repeat("x", 2*1024*1024)})
	select {
	case <-enteredWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("mid-turn write did not reach blocked stdin.Write")
	}
	time.Sleep(25 * time.Millisecond)

	h.stopAsync()
	h.waitReply("Execution stopped", 5*time.Second)

	for _, r := range h.replies() {
		if strings.Contains(r, "P.S. delivered") {
			t.Fatalf("blocked /ps must not succeed after /stop: %v", h.replies())
		}
	}
	h.send(map[string]any{"type": "message", "content": "alive"})
	h.waitReply("ALIVE8767", 5*time.Second)
	if got := h.conns.Load(); got != 1 {
		t.Fatalf("ws connections = %d, want 1", got)
	}
}

func TestAgyACPInboundReplyBrokenPipeTerminatesTurnWhileStdoutOpen(t *testing.T) {
	t.Run("single_inbound_reply_broken_pipe", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = pr.Close()
		defer func() { _ = pw.Close() }()

		s := newUnitAgyACPSession()
		s.asyncReplies = make(chan any, agyACPAsyncReplyQueueCap)
		s.stdin = pw
		s.wg.Add(1)
		go s.writeACPReplies()
		t.Cleanup(func() {
			s.cancel()
			s.closeStdin()
			s.wg.Wait()
		})

		midHandover := make(chan error, 1)
		s.stateMu.Lock()
		s.prompts["1"] = &agyACPPrompt{}
		s.prompts["2"] = &agyACPPrompt{handover: midHandover}
		s.stateMu.Unlock()

		line, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      99,
			"method":  "fs/read_text_file",
			"params":  map[string]any{},
		})
		s.dispatchACP(line)

		select {
		case herr := <-midHandover:
			if !errors.Is(herr, core.ErrMidTurnDeliveryUncertain) {
				t.Fatalf("expected ErrMidTurnDeliveryUncertain on handover, got %v", herr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handover settlement after reply broken pipe")
		}

		var gotErr, gotRes bool
		deadline := time.After(2 * time.Second)
		for !gotErr || !gotRes {
			select {
			case ev := <-s.Events():
				switch ev.Type {
				case core.EventError:
					if ev.Error == nil || !strings.Contains(ev.Error.Error(), "reply write failed") {
						t.Fatalf("unexpected error event: %+v", ev)
					}
					gotErr = true
				case core.EventResult:
					if !ev.Done || ev.Metadata["agy_usage_incomplete"] != true {
						t.Fatalf("unexpected result event: %+v", ev)
					}
					gotRes = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for terminal events after reply EPIPE (gotErr=%v gotRes=%v)", gotErr, gotRes)
			}
		}

		if s.Alive() {
			t.Fatal("expected Alive() == false after async reply EPIPE")
		}
		select {
		case <-s.ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("expected session context canceled after async reply EPIPE")
		}
	})

	t.Run("respond_permission_broken_pipe_with_full_events_does_not_deadlock", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = pr.Close()
		defer func() { _ = pw.Close() }()

		s := newUnitAgyACPSession()
		s.stdin = pw
		s.stateMu.Lock()
		s.prompts["1"] = &agyACPPrompt{}
		s.stateMu.Unlock()
		s.permMu.Lock()
		s.permissions["perm-1"] = agyACPPermission{id: json.RawMessage(`"perm-1"`)}
		s.permMu.Unlock()
		t.Cleanup(func() { s.cancel() })

		for i := 0; i < cap(s.events); i++ {
			s.events <- core.Event{Type: core.EventText, Content: "fill"}
		}

		respDone := make(chan error, 1)
		go func() {
			respDone <- s.RespondPermission("perm-1", core.PermissionResult{Behavior: "allow"})
		}()

		select {
		case rerr := <-respDone:
			if rerr == nil {
				t.Fatal("expected RespondPermission error on broken pipe")
			}
		case <-time.After(time.Second):
			t.Fatal("RespondPermission deadlocked with saturated event buffer")
		}

		var gotErr, gotRes bool
		deadline := time.After(2 * time.Second)
		for !gotErr || !gotRes {
			select {
			case ev := <-s.Events():
				switch ev.Type {
				case core.EventError:
					gotErr = true
				case core.EventResult:
					if ev.Done && ev.Metadata["agy_usage_incomplete"] == true {
						gotRes = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for terminal events after RespondPermission EPIPE (gotErr=%v gotRes=%v)", gotErr, gotRes)
			}
		}
		if s.Alive() {
			t.Fatal("expected Alive() == false after RespondPermission EPIPE")
		}
	})
}

type recordingMethodWriteCloser struct {
	mu      sync.Mutex
	methods []string
	closed  bool
}

func (w *recordingMethodWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	for _, line := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		if line == "" {
			continue
		}
		var msg struct {
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &msg) == nil && msg.Method != "" {
			w.methods = append(w.methods, msg.Method)
		}
	}
	return len(p), nil
}

func (w *recordingMethodWriteCloser) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

func (w *recordingMethodWriteCloser) snapshotMethods() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.methods...)
}

type rolloverWrapAgySession struct {
	*agyACPSession
	starts     atomic.Int32
	ps1Entered chan struct{}
	ps1Release chan struct{}
	once       sync.Once
}

func (s *rolloverWrapAgySession) StartMidTurn(ctx context.Context, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (<-chan error, error) {
	n := s.starts.Add(1)
	if n == 1 && s.ps1Entered != nil {
		s.once.Do(func() { close(s.ps1Entered) })
		<-s.ps1Release
	}
	return s.agyACPSession.StartMidTurn(ctx, prompt, messageID, images, files)
}

func TestAgyACPStartMidTurnRejectedAfterCancelTurnWhilePromptOpen(t *testing.T) {
	t.Run("after_cancel_turn_written", func(t *testing.T) {
		s := newUnitAgyACPSession()
		defer s.cancel()
		rec := &recordingMethodWriteCloser{}
		s.stdin = rec

		s.stateMu.Lock()
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)
		s.prompts["1"] = &agyACPPrompt{}
		s.stateMu.Unlock()

		if err := s.CancelTurn(); err != nil {
			t.Fatalf("CancelTurn failed: %v", err)
		}

		if _, err := s.StartMidTurn(context.Background(), "stale-after-cancel", "", nil, nil); err == nil {
			t.Fatal("expected StartMidTurn to be rejected after CancelTurn while prompt still open")
		}

		methods := rec.snapshotMethods()
		if len(methods) != 1 || methods[0] != "session/cancel" {
			t.Fatalf("written JSON-RPC methods = %v, want only [session/cancel]", methods)
		}
	})

	t.Run("cancelled_ctx_before_write_after_state_check", func(t *testing.T) {
		s := newUnitAgyACPSession()
		defer s.cancel()
		rec := &recordingMethodWriteCloser{}
		s.stdin = rec

		s.stateMu.Lock()
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)
		s.prompts["1"] = &agyACPPrompt{}
		s.stateMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.StartMidTurn(ctx, "stale-cancelled-ctx", "", nil, nil); err == nil {
			t.Fatal("expected StartMidTurn to reject cancelled context with zero bytes written")
		}
		if methods := rec.snapshotMethods(); len(methods) != 0 {
			t.Fatalf("expected zero writes for cancelled ctx, got %v", methods)
		}
	})

	t.Run("cloud_web_ps_queued_across_natural_turn_rollover_does_not_leak_to_next_turn", func(t *testing.T) {
		ps1Entered := make(chan struct{})
		ps1Release := make(chan struct{})
		var wrapped *rolloverWrapAgySession
		var sessionCount atomic.Int32
		h := startAgyCloudWebHarnessWithWrap(t, func(acp *agyACPSession) core.AgentSession {
			if sessionCount.Add(1) == 1 {
				wrapped = &rolloverWrapAgySession{
					agyACPSession: acp,
					ps1Entered:    ps1Entered,
					ps1Release:    ps1Release,
				}
				return wrapped
			}
			return acp
		})

		h.send(map[string]any{"type": "message", "content": "natural-rollover-turn1"})
		_ = waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
		h.waitReply("run_command", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "/ps first-ps-block"})
		select {
		case <-ps1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("/ps #1 did not enter StartMidTurn")
		}
		h.send(map[string]any{"type": "message", "content": "/ps second-ps-should-not-leak"})
		h.send(map[string]any{"type": "message", "content": "natural-rollover-turn2"})

		if err := os.WriteFile(filepath.Join(h.agent.workDir, "finish_turn1"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.waitReply("ROLLOVER_TURN1_OK", 5*time.Second)
		h.waitReply("turn2_tool", 5*time.Second)

		close(ps1Release)
		h.waitReply("No task is currently running.", 5*time.Second)

		if got := wrapped.starts.Load(); got != 1 {
			t.Fatalf("StartMidTurn calls = %d, want 1 (/ps #2 must not run during Turn 2)", got)
		}

		if err := os.WriteFile(filepath.Join(h.agent.workDir, "finish_turn2"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.waitReply("ROLLOVER_TURN2_OK", 5*time.Second)
		if got := h.conns.Load(); got != 1 {
			t.Fatalf("ws connections = %d, want 1", got)
		}
	})
}

type blockingNoopWriteCloser struct {
	mu     sync.Mutex
	closed bool
}

func (w *blockingNoopWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func (w *blockingNoopWriteCloser) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

type perm2BlockingWriteCloser struct {
	inner   io.WriteCloser
	entered chan struct{}
	closed  chan struct{}
	entOnce sync.Once
	clsOnce sync.Once
}

func (w *perm2BlockingWriteCloser) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "permission-approve-2") {
		w.entOnce.Do(func() { close(w.entered) })
		<-w.closed
		return 0, io.ErrClosedPipe
	}
	return w.inner.Write(p)
}

func (w *perm2BlockingWriteCloser) Close() error {
	w.clsOnce.Do(func() { close(w.closed) })
	return w.inner.Close()
}

func TestAgyACPCancelTurnBoundedWhenStateMuBlockedByFullEvents(t *testing.T) {
	t.Run("unit_state_mu_held_by_full_events_returns_within_timeout", func(t *testing.T) {
		s := newUnitAgyACPSession()
		s.stdin = &blockingNoopWriteCloser{}
		s.stateMu.Lock()
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.prompts["1"] = &agyACPPrompt{}
		s.stateMu.Unlock()

		for i := 0; i < cap(s.events); i++ {
			s.events <- core.Event{Type: core.EventText, Content: "fill"}
		}

		updateLine, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": "unit-session",
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "t-blocked",
					"name":          "run_command",
					"status":        "in_progress",
				},
			},
		})
		dispatchDone := make(chan struct{})
		go func() {
			s.dispatchACP(updateLine)
			close(dispatchDone)
		}()

		lockDeadline := time.Now().Add(time.Second)
		for time.Now().Before(lockDeadline) {
			if !s.stateMu.TryLock() {
				break
			}
			s.stateMu.Unlock()
			time.Sleep(time.Millisecond)
		}
		if s.stateMu.TryLock() {
			s.stateMu.Unlock()
			t.Fatal("expected dispatchACP to hold s.stateMu while waiting on full event buffer")
		}

		start := time.Now()
		err := s.CancelTurn()
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "cancel timed out") {
			t.Fatalf("expected cancel timeout error, got %v", err)
		}
		if elapsed >= 600*time.Millisecond {
			t.Fatalf("CancelTurn took %v waiting on stateMu; expected < 600ms", elapsed)
		}

		_ = s.Close()
		_ = drainACPEvents(s.events)
		select {
		case <-dispatchDone:
		case <-time.After(time.Second):
			t.Fatal("dispatchACP did not unblock after Close")
		}
	})

	t.Run("engine_approve_all_wedged_stdin_full_events_stop_recovers", func(t *testing.T) {
		enteredPerm2Write := make(chan struct{})
		var sessionCount atomic.Int32
		h := startAgyCloudWebHarnessWithWrap(t, func(acp *agyACPSession) core.AgentSession {
			if sessionCount.Add(1) == 1 {
				acp.stdin = &perm2BlockingWriteCloser{
					inner:   acp.stdin,
					entered: enteredPerm2Write,
					closed:  make(chan struct{}),
				}
			}
			return acp
		})

		h.send(map[string]any{"type": "message", "content": "approve-all-flood-events-block-stdin"})
		acp := waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
		h.waitReply("allow all test", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "allow all"})

		select {
		case <-enteredPerm2Write:
		case <-time.After(5 * time.Second):
			t.Fatal("Approve All RespondPermission did not hit wedged perm2 stdin write")
		}

		fillDeadline := time.Now().Add(5 * time.Second)
		for len(acp.events) < cap(acp.events) && time.Now().Before(fillDeadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(acp.events) < cap(acp.events) {
			t.Fatalf("expected ACP events buffer saturated (%d/%d)", len(acp.events), cap(acp.events))
		}
		time.Sleep(25 * time.Millisecond)

		h.stopAsync()
		h.waitReply("Execution stopped", 3*time.Second)

		h.send(map[string]any{"type": "message", "content": "alive"})
		h.waitReply("ALIVE8767", 5*time.Second)
		if got := h.conns.Load(); got != 1 {
			t.Fatalf("ws connections = %d, want 1", got)
		}
	})
}

func TestAgyACPRespondPermissionSucceedsWhenStateMuHeldByFullEvents(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	w := &recordingNopWriteCloser{}
	s.stdin = w
	s.stateMu.Lock()
	s.turnSequence = 1
	s.activeTurnSeq.Store(1)
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()
	s.permMu.Lock()
	s.permissions["\"perm-1\""] = agyACPPermission{
		id: json.RawMessage(`"perm-1"`),
		options: []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		}{{ID: "opt-allow", Kind: "allow_once"}},
	}
	s.permMu.Unlock()

	for i := 0; i < cap(s.events); i++ {
		s.events <- core.Event{Type: core.EventText, Content: "fill"}
	}

	updateLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "t-perm-blocked",
				"name":          "run_command",
				"status":        "in_progress",
			},
		},
	})
	dispatchDone := make(chan struct{})
	go func() {
		s.dispatchACP(updateLine)
		close(dispatchDone)
	}()

	lockDeadline := time.Now().Add(time.Second)
	for time.Now().Before(lockDeadline) {
		if !s.stateMu.TryLock() {
			break
		}
		s.stateMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if s.stateMu.TryLock() {
		s.stateMu.Unlock()
		t.Fatal("expected dispatchACP to hold s.stateMu inside full emitACP")
	}

	respErr := make(chan error, 1)
	go func() {
		respErr <- s.RespondPermission("\"perm-1\"", core.PermissionResult{Behavior: "allow"})
	}()

	select {
	case err := <-respErr:
		if err != nil {
			t.Fatalf("RespondPermission failed while stateMu held: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RespondPermission deadlocked with full events holding stateMu after successful write")
	}

	s.permMu.Lock()
	remaining := len(s.permissions)
	s.permMu.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining permissions = %d, want 0 after RespondPermission", remaining)
	}
	lines := w.snapshotLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "opt-allow") {
		t.Fatalf("unexpected written permission lines: %v", lines)
	}

	s.cancel()
	_ = drainACPEvents(s.events)
	select {
	case <-dispatchDone:
	case <-time.After(time.Second):
		t.Fatal("dispatchACP did not unblock after drain")
	}
}

func startScriptedUnitACP(t *testing.T, timeout time.Duration, onPrompt func(s *agyACPSession, id json.RawMessage, text string, call int)) *agyACPSession {
	t.Helper()
	pr, pw := io.Pipe()
	base := newAntigravitySessionState(context.Background(), "agy", nil, "/tmp", "gemini-3.8-flash-high", "yolo", "", nil, timeout)
	s := &agyACPSession{
		antigravitySession: base,
		stdin:              pw,
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		idleTools:          make(map[string]struct{}),
		ready:              true,
	}
	s.chatID.Store("unit-session")

	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		scanner := bufio.NewScanner(pr)
		calls := 0
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				continue
			}
			if req.Method == "session/prompt" && len(req.Params.Prompt) > 0 {
				calls++
				idCopy := append(json.RawMessage(nil), req.ID...)
				onPrompt(s, idCopy, req.Params.Prompt[0].Text, calls)
			}
		}
	}()
	t.Cleanup(func() {
		_ = s.Close()
		_ = pr.Close()
		<-scannerDone
	})
	return s
}

func TestAgyACPNextTurnIsolatedAfterUnsettledCancel(t *testing.T) {
	t.Run("waits_for_cancelled_prompt_then_emits_turn2_result", func(t *testing.T) {
		p1Written := make(chan json.RawMessage, 1)
		p2Written := make(chan struct{})
		s := startScriptedUnitACP(t, 0, func(s *agyACPSession, id json.RawMessage, _ string, call int) {
			if call == 1 {
				p1Written <- id
				return
			}
			if call == 2 {
				close(p2Written)
				up, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "unit-session",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "TURN2_OK"},
						},
					},
				})
				s.dispatchACP(up)
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  map[string]any{"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 40, "outputTokens": 10}},
				})
				s.dispatchACP(resp)
			}
		})

		if err := s.Send("turn1", "", nil, nil); err != nil {
			t.Fatal(err)
		}
		p1ID := <-p1Written
		if err := s.CancelTurn(); err != nil {
			t.Fatal(err)
		}

		go func() {
			time.Sleep(25 * time.Millisecond)
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      p1ID,
				"result":  map[string]any{"stopReason": "cancelled", "usage": map[string]any{"inputTokens": 5, "outputTokens": 0}},
			})
			s.dispatchACP(resp)
		}()

		if err := s.Send("turn2", "", nil, nil); err != nil {
			t.Fatalf("Send(turn2) failed after cancelled Turn 1 settled: %v", err)
		}
		select {
		case <-p2Written:
		case <-time.After(time.Second):
			t.Fatal("Turn 2 prompt was not written")
		}

		if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "TURN2_OK" {
			t.Fatalf("Turn 2 text = %q, want TURN2_OK", got)
		}
		res := nextAgyACPEvent(t, s, core.EventResult)
		if !res.Done || res.InputTokens != 40 {
			t.Fatalf("unexpected Turn 2 EventResult: %+v", res)
		}
	})

	t.Run("configured_timeout_fires_on_turn2_after_cancelled_turn1", func(t *testing.T) {
		p1Written := make(chan json.RawMessage, 1)
		s := startScriptedUnitACP(t, 60*time.Millisecond, func(s *agyACPSession, id json.RawMessage, _ string, call int) {
			if call == 1 {
				p1Written <- id
			}
		})

		if err := s.Send("turn1", "", nil, nil); err != nil {
			t.Fatal(err)
		}
		p1ID := <-p1Written
		if err := s.CancelTurn(); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      p1ID,
				"result":  map[string]any{"stopReason": "cancelled"},
			})
			s.dispatchACP(resp)
		}()

		if err := s.Send("turn2-stalls", "", nil, nil); err != nil {
			t.Fatalf("Send(turn2) failed: %v", err)
		}

		var gotTimeoutErr, gotRes bool
		deadline := time.After(500 * time.Millisecond)
		for !gotTimeoutErr || !gotRes {
			select {
			case ev := <-s.Events():
				switch ev.Type {
				case core.EventError:
					if ev.Error != nil && strings.Contains(ev.Error.Error(), "timed out") {
						gotTimeoutErr = true
					}
				case core.EventResult:
					if ev.Done {
						gotRes = true
					}
				}
			case <-deadline:
				t.Fatalf("Turn 2 configured 60ms timeout did not fire (gotTimeoutErr=%v gotRes=%v)", gotTimeoutErr, gotRes)
			}
		}
		if s.Alive() {
			t.Fatal("expected session fenced after Turn 2 timeout")
		}
	})

	t.Run("wedged_cancelled_prompt_retires_transport_on_next_send", func(t *testing.T) {
		origWait := agyACPCancelReuseWait
		agyACPCancelReuseWait = 80 * time.Millisecond
		t.Cleanup(func() { agyACPCancelReuseWait = origWait })

		s := newUnitAgyACPSession()
		defer s.cancel()
		s.stdin = &recordingNopWriteCloser{}
		s.stateMu.Lock()
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)
		s.prompts["1"] = &agyACPPrompt{}
		s.stateMu.Unlock()

		if err := s.CancelTurn(); err != nil {
			t.Fatalf("CancelTurn failed: %v", err)
		}

		start := time.Now()
		err := s.Send("turn2-while-p1-wedged", "", nil, nil)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected Send to fail and retire wedged transport when cancelled prompt never settles")
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("Send waited too long (%v) on wedged cancelled prompt", elapsed)
		}
		if s.Alive() {
			t.Fatal("expected Alive() == false after retiring wedged cancelled transport")
		}
		if s.ctx.Err() == nil {
			t.Fatal("expected session context canceled after retiring wedged cancelled transport")
		}
	})

	t.Run("cloud_web_wedged_cancel_next_message_recycles_and_succeeds", func(t *testing.T) {
		origWait := agyACPCancelReuseWait
		agyACPCancelReuseWait = 80 * time.Millisecond
		t.Cleanup(func() { agyACPCancelReuseWait = origWait })

		h := startAgyCloudWebHarness(t)

		h.send(map[string]any{"type": "message", "content": "first"})
		acp := waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
		h.waitReply("run_command", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "/ps stall-late"})

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			acp.stateMu.Lock()
			settled := acp.usage.InputTokens == 100 && len(acp.prompts) == 1 && acp.turnTimer == nil && acp.turnDeadline.IsZero()
			acp.stateMu.Unlock()
			if settled {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		h.send(map[string]any{"type": "message", "content": "/stop"})
		h.waitReply("Execution stopped", 5*time.Second)

		h.send(map[string]any{"type": "message", "content": "alive"})
		h.waitReply("ALIVE8767", 5*time.Second)
		if acp.Alive() {
			t.Fatal("expected wedged session #1 to be retired when recycled for Turn 2")
		}
		if got := h.conns.Load(); got != 1 {
			t.Fatalf("ws connections = %d, want 1", got)
		}
	})
}

type hookWriteCloser struct {
	mu      sync.Mutex
	onWrite func(call int, p []byte) error
	writes  int
	closed  bool
}

func (w *hookWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	call := w.writes
	hook := w.onWrite
	w.mu.Unlock()
	if hook != nil {
		if err := hook(call, append([]byte(nil), p...)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *hookWriteCloser) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

func TestAgyACPRespondPermissionReusedIDDoesNotDeleteNextRequest(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.stateMu.Lock()
	s.turnSequence = 1
	s.activeTurnSeq.Store(1)
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()

	makePermLine := func(tool string) []byte {
		line, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      42,
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "unit-session",
				"toolCall": map[string]any{
					"name": tool,
				},
				"options": []map[string]any{
					{"optionId": "opt-allow", "kind": "allow_once"},
					{"optionId": "opt-reject", "kind": "reject_once"},
				},
			},
		})
		return line
	}

	var written []string
	var wrMu sync.Mutex
	w := &hookWriteCloser{}
	w.onWrite = func(call int, p []byte) error {
		wrMu.Lock()
		written = append(written, strings.TrimSpace(string(p)))
		wrMu.Unlock()
		if call == 1 {
			s.dispatchACP(makePermLine("SecondTool"))
			ev := nextAgyACPEvent(t, s, core.EventPermissionRequest)
			if ev.RequestID != "42" || ev.ToolName != "SecondTool" {
				return fmt.Errorf("unexpected second permission event: %+v", ev)
			}
		}
		return nil
	}
	s.stdin = w

	s.dispatchACP(makePermLine("FirstTool"))
	ev1 := nextAgyACPEvent(t, s, core.EventPermissionRequest)
	if ev1.RequestID != "42" || ev1.ToolName != "FirstTool" {
		t.Fatalf("unexpected first permission event: %+v", ev1)
	}

	if err := s.RespondPermission("42", core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatalf("first RespondPermission failed: %v", err)
	}
	if err := s.RespondPermission("42", core.PermissionResult{Behavior: "deny"}); err != nil {
		t.Fatalf("second RespondPermission with reused ID failed (stale delete?): %v", err)
	}
	if err := s.RespondPermission("42", core.PermissionResult{Behavior: "allow"}); err == nil {
		t.Fatal("expected third RespondPermission for already-claimed ID to fail")
	}

	wrMu.Lock()
	defer wrMu.Unlock()
	if len(written) != 2 {
		t.Fatalf("written responses = %d, want 2: %v", len(written), written)
	}
	if !strings.Contains(written[0], "opt-allow") || !strings.Contains(written[1], "opt-reject") {
		t.Fatalf("unexpected written responses: %v", written)
	}
}

type scriptedACPUnitAgent struct {
	*Agent
	start func(ctx context.Context, sessionID string) (core.AgentSession, error)
}

func (a *scriptedACPUnitAgent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	return a.start(ctx, sessionID)
}

type recordedReply struct {
	replyCtx string
	content  string
}

type scriptedReplyPlatform struct {
	mu      sync.Mutex
	records []recordedReply
	notify  chan struct{}
}

func (p *scriptedReplyPlatform) Name() string                    { return "test" }
func (p *scriptedReplyPlatform) Start(core.MessageHandler) error { return nil }
func (p *scriptedReplyPlatform) Stop() error                     { return nil }
func (p *scriptedReplyPlatform) Reply(_ context.Context, replyCtx any, content string) error {
	return p.Send(context.Background(), replyCtx, content)
}
func (p *scriptedReplyPlatform) Send(_ context.Context, replyCtx any, content string) error {
	ctxStr, _ := replyCtx.(string)
	p.mu.Lock()
	p.records = append(p.records, recordedReply{replyCtx: ctxStr, content: content})
	p.mu.Unlock()
	select {
	case p.notify <- struct{}{}:
	default:
	}
	return nil
}
func (p *scriptedReplyPlatform) waitMatch(t *testing.T, replyCtx, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		p.mu.Lock()
		for _, r := range p.records {
			if r.replyCtx == replyCtx && strings.Contains(r.content, substr) {
				p.mu.Unlock()
				return
			}
		}
		p.mu.Unlock()
		select {
		case <-p.notify:
		case <-deadline:
			p.mu.Lock()
			recs := append([]recordedReply(nil), p.records...)
			p.mu.Unlock()
			t.Fatalf("timed out waiting for replyCtx=%q substr=%q; records=%+v", replyCtx, substr, recs)
		}
	}
}
func (p *scriptedReplyPlatform) snapshot() []recordedReply {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]recordedReply(nil), p.records...)
}

func TestAgyACPEngineStopTimelyCancelReuseDoesNotLeakNextTurnToOldReplyCtx(t *testing.T) {
	p := &scriptedReplyPlatform{notify: make(chan struct{}, 32)}
	pr, pw := io.Pipe()
	p1Written := make(chan json.RawMessage, 1)
	cancelWritten := make(chan struct{}, 1)
	p2Written := make(chan json.RawMessage, 1)
	permWritten := make(chan struct{}, 1)

	var sessPtr atomic.Pointer[agyACPSession]
	var spawns atomic.Int32
	var cancelOnce sync.Once
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		scanner := bufio.NewScanner(pr)
		prompts := 0
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				continue
			}
			switch {
			case req.Method == "session/prompt":
				prompts++
				idCopy := append(json.RawMessage(nil), req.ID...)
				switch prompts {
				case 1:
					p1Written <- idCopy
				case 2:
					p2Written <- idCopy
				}
			case req.Method == "session/cancel":
				cancelOnce.Do(func() { close(cancelWritten) })
			case len(req.Result) > 0 && string(req.ID) == `"perm-t2"`:
				select {
				case permWritten <- struct{}{}:
				default:
				}
			}
		}
	}()

	ag := &scriptedACPUnitAgent{
		Agent: &Agent{workDir: t.TempDir(), model: "gemini-4-neon", effort: "high", mode: "default"},
		start: func(_ context.Context, _ string) (core.AgentSession, error) {
			if spawns.Add(1) > 1 {
				return nil, fmt.Errorf("unexpected second session spawn")
			}
			base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
			s := &agyACPSession{
				antigravitySession: base,
				stdin:              pw,
				waiters:            make(map[string]chan agyACPReply),
				prompts:            make(map[string]*agyACPPrompt),
				permissions:        make(map[string]agyACPPermission),
				ready:              true,
			}
			s.chatID.Store("unit-session")
			sessPtr.Store(s)
			return s, nil
		},
	}

	e := core.NewEngine("acp-timely-cancel-reuse", ag, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Stop()
		_ = pw.Close()
		_ = pr.Close()
		<-scannerDone
	})

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "m1",
		Content:    "turn-1-work",
		ReplyCtx:   "turn-1",
	})
	var p1ID json.RawMessage
	select {
	case p1ID = <-p1Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 1 prompt was not written")
	}

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "stop1",
			Content:    "/stop",
			ReplyCtx:   "turn-1",
		})
	}()
	select {
	case <-cancelWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("session/cancel was not written")
	}
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("/stop did not complete")
	}

	go func() {
		time.Sleep(30 * time.Millisecond)
		s := sessPtr.Load()
		resp, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      p1ID,
			"result":  map[string]any{"stopReason": "cancelled"},
		})
		s.dispatchACP(resp)
	}()

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "m2",
		Content:    "turn-2-work",
		ReplyCtx:   "turn-2",
	})
	var p2ID json.RawMessage
	select {
	case p2ID = <-p2Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 2 prompt was not written on the reused transport")
	}

	s := sessPtr.Load()
	permReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "perm-t2",
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": "unit-session",
			"toolCall":  map[string]any{"name": "Turn2PermTool"},
			"options": []map[string]any{
				{"optionId": "opt-allow", "kind": "allow_once"},
			},
		},
	})
	s.dispatchACP(permReq)
	p.waitMatch(t, "turn-2", "Turn2PermTool", 2*time.Second)

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "perm-allow",
		Content:    "allow",
		ReplyCtx:   "turn-2",
	})
	select {
	case <-permWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 2 permission approval was not written to stdin")
	}

	up, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "TURN2_REUSE_OK"},
			},
		},
	})
	s.dispatchACP(up)
	resp2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      p2ID,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(resp2)

	p.waitMatch(t, "turn-2", "TURN2_REUSE_OK", 2*time.Second)
	if spawns.Load() != 1 {
		t.Fatalf("StartSession calls = %d, want 1 (same ACP transport reused)", spawns.Load())
	}
	for _, r := range p.snapshot() {
		if r.replyCtx == "turn-1" && (strings.Contains(r.content, "Turn2PermTool") || strings.Contains(r.content, "TURN2_REUSE_OK")) {
			t.Fatalf("Turn 2 event leaked to stale Turn 1 replyCtx: %+v", r)
		}
	}
}

type blockingPermissionWriteCloser struct {
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
	mu        sync.Mutex
	writes    []string
}

func (b *blockingPermissionWriteCloser) Write(p []byte) (int, error) {
	text := string(p)
	b.mu.Lock()
	b.writes = append(b.writes, text)
	b.mu.Unlock()
	if strings.Contains(text, `"outcome"`) {
		block := false
		b.enterOnce.Do(func() {
			block = true
			close(b.entered)
		})
		if block {
			<-b.release
		}
	}
	return len(p), nil
}

func (b *blockingPermissionWriteCloser) Close() error { return nil }

func TestAgyACPStartMidTurnBlockedWhilePermissionReplyWriteInFlight(t *testing.T) {
	writer := &blockingPermissionWriteCloser{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	unlockWrite := func() { releaseOnce.Do(func() { close(writer.release) }) }
	t.Cleanup(unlockWrite)

	base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
	s := &agyACPSession{
		antigravitySession: base,
		asyncReplies:       make(chan any, 8),
		effort:             "high",
		stdin:              writer,
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		idleTools:          make(map[string]struct{}),
		ready:              true,
	}
	s.chatID.Store("perm-inflight-session")
	s.prompts["p1"] = &agyACPPrompt{}
	s.turnSequence = 1
	s.activeTurnSeq.Store(1)
	s.primaryWrittenSeq.Store(1)

	permReq1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      77,
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": "perm-inflight-session",
			"toolCall":  map[string]any{"name": "FirstPermTool"},
			"options": []map[string]any{
				{"optionId": "opt-allow-1", "kind": "allow_once"},
			},
		},
	})
	s.dispatchACP(permReq1)
	ev1 := nextAgyACPEvent(t, s, core.EventPermissionRequest)
	if ev1.RequestID != "77" {
		t.Fatalf("unexpected first permission RequestID=%q", ev1.RequestID)
	}

	respondDone1 := make(chan error, 1)
	go func() {
		respondDone1 <- s.RespondPermission(ev1.RequestID, core.PermissionResult{Behavior: "allow"})
	}()

	select {
	case <-writer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("RespondPermission did not reach stdin write")
	}

	if _, err := s.StartMidTurn(context.Background(), "blocked-during-write", "m-mid-1", nil, nil); err == nil || !strings.Contains(err.Error(), "waiting for a permission") {
		t.Fatalf("expected StartMidTurn blocked while permission reply write is in flight, got err=%v", err)
	}
	s.stateMu.Lock()
	promptsWhileInflight := len(s.prompts)
	s.stateMu.Unlock()
	if promptsWhileInflight != 1 {
		t.Fatalf("prompts count = %d while mid-turn blocked, want 1", promptsWhileInflight)
	}

	permReq2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      77,
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": "perm-inflight-session",
			"toolCall":  map[string]any{"name": "ReusedPermTool"},
			"options": []map[string]any{
				{"optionId": "opt-allow-reused", "kind": "allow_once"},
			},
		},
	})
	s.dispatchACP(permReq2)
	ev2 := nextAgyACPEvent(t, s, core.EventPermissionRequest)
	if ev2.RequestID != "77" {
		t.Fatalf("unexpected reused permission RequestID=%q", ev2.RequestID)
	}

	unlockWrite()
	select {
	case err := <-respondDone1:
		if err != nil {
			t.Fatalf("RespondPermission #1 failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RespondPermission #1 did not complete")
	}

	if _, err := s.StartMidTurn(context.Background(), "blocked-on-reused-perm", "m-mid-2", nil, nil); err == nil || !strings.Contains(err.Error(), "waiting for a permission") {
		t.Fatalf("expected StartMidTurn blocked on reused permission ID, got err=%v", err)
	}

	if err := s.RespondPermission(ev2.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatalf("RespondPermission #2 failed: %v", err)
	}

	s.permMu.Lock()
	remainingPerms := len(s.permissions)
	inflightAfter := s.inflightPermissions
	s.permMu.Unlock()
	if remainingPerms != 0 || inflightAfter != 0 {
		t.Fatalf("expected clean permission state after replies, got remaining=%d inflight=%d", remainingPerms, inflightAfter)
	}

	if _, err := s.StartMidTurn(context.Background(), "after-perm", "m-mid-3", nil, nil); err != nil {
		t.Fatalf("expected StartMidTurn to succeed once permission reply finished, got err=%v", err)
	}
	writer.mu.Lock()
	allWrites := strings.Join(writer.writes, "\n")
	writer.mu.Unlock()
	if !strings.Contains(allWrites, "opt-allow-reused") || !strings.Contains(allWrites, "after-perm") {
		t.Fatalf("expected both reused permission reply and post-permission mid-turn prompt in writes: %s", allWrites)
	}
}

type hookCurrentIDACPSession struct {
	*agyACPSession
	idHookActive atomic.Bool
	enteredErr   chan struct{}
	releaseErr   chan struct{}
	enteredOnce  sync.Once
}

func (s *hookCurrentIDACPSession) CurrentSessionID() string {
	if s.idHookActive.CompareAndSwap(true, false) {
		s.enteredOnce.Do(func() { close(s.enteredErr) })
		<-s.releaseErr
	}
	return s.agyACPSession.CurrentSessionID()
}

func TestAgyACPEngineStopEventErrorPreservesResyncAndDrainsTrailingResult(t *testing.T) {
	p := &scriptedReplyPlatform{notify: make(chan struct{}, 32)}
	pr, pw := io.Pipe()
	p1Written := make(chan json.RawMessage, 1)
	cancelWritten := make(chan struct{}, 1)
	p2Written := make(chan json.RawMessage, 1)

	var sessPtr atomic.Pointer[hookCurrentIDACPSession]
	var spawns atomic.Int32
	var cancelOnce sync.Once
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		scanner := bufio.NewScanner(pr)
		prompts := 0
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				continue
			}
			switch req.Method {
			case "session/prompt":
				prompts++
				idCopy := append(json.RawMessage(nil), req.ID...)
				switch prompts {
				case 1:
					p1Written <- idCopy
				case 2:
					p2Written <- idCopy
				}
			case "session/cancel":
				cancelOnce.Do(func() { close(cancelWritten) })
			}
		}
	}()

	enteredErr := make(chan struct{})
	releaseErr := make(chan struct{})
	var releaseOnce sync.Once
	unlockErr := func() { releaseOnce.Do(func() { close(releaseErr) }) }
	t.Cleanup(unlockErr)

	ag := &scriptedACPUnitAgent{
		Agent: &Agent{workDir: t.TempDir(), model: "gemini-4-neon", effort: "high", mode: "default"},
		start: func(_ context.Context, _ string) (core.AgentSession, error) {
			if spawns.Add(1) > 1 {
				return nil, fmt.Errorf("unexpected second session spawn")
			}
			base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
			inner := &agyACPSession{
				antigravitySession: base,
				effort:             "high",
				stdin:              pw,
				waiters:            make(map[string]chan agyACPReply),
				prompts:            make(map[string]*agyACPPrompt),
				permissions:        make(map[string]agyACPPermission),
				ready:              true,
			}
			inner.chatID.Store("unit-session")
			wrapped := &hookCurrentIDACPSession{
				agyACPSession: inner,
				enteredErr:    enteredErr,
				releaseErr:    releaseErr,
			}
			sessPtr.Store(wrapped)
			return wrapped, nil
		},
	}

	e := core.NewEngine("acp-err-resync", ag, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Stop()
		_ = pw.Close()
		_ = pr.Close()
		<-scannerDone
	})

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "m1",
		Content:    "turn-1",
		ReplyCtx:   "turn-1",
	})
	var p1ID json.RawMessage
	select {
	case p1ID = <-p1Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 1 prompt was not written")
	}

	s := sessPtr.Load()
	s.idHookActive.Store(true)
	// ACP JSON-RPC error emits EventError followed immediately by EventResult(Done=true).
	errResp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      p1ID,
		"error":   map[string]any{"code": -32000, "message": "turn1 acp failure"},
	})
	s.dispatchACP(errResp)

	select {
	case <-enteredErr:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 1 did not enter EventError CurrentSessionID hook")
	}

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "stop1",
			Content:    "/stop",
			ReplyCtx:   "turn-1",
		})
	}()
	select {
	case <-cancelWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("session/cancel was not written")
	}
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("/stop did not complete")
	}

	unlockErr()
	p.waitMatch(t, "turn-1", "turn1 acp failure", 2*time.Second)

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "m2",
		Content:    "turn-2",
		ReplyCtx:   "turn-2",
	})
	var p2ID json.RawMessage
	select {
	case p2ID = <-p2Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 2 prompt was not written")
	}

	up, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "TURN2_ACP_AFTER_ERR_OK"},
			},
		},
	})
	s.dispatchACP(up)
	resp2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      p2ID,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(resp2)

	p.waitMatch(t, "turn-2", "TURN2_ACP_AFTER_ERR_OK", 2*time.Second)
	if spawns.Load() != 1 {
		t.Fatalf("StartSession calls = %d, want 1", spawns.Load())
	}
}

type orphanRecallPlatform struct {
	*scriptedReplyPlatform
	onSend   func(replyCtx, content string)
	onRecall func(ctx context.Context, replyCtx any) (bool, error)
}

func (p *orphanRecallPlatform) Reply(ctx context.Context, replyCtx any, content string) error {
	return p.Send(ctx, replyCtx, content)
}

func (p *orphanRecallPlatform) Send(ctx context.Context, replyCtx any, content string) error {
	if p.onSend != nil {
		ctxStr, _ := replyCtx.(string)
		p.onSend(ctxStr, content)
	}
	return p.scriptedReplyPlatform.Send(ctx, replyCtx, content)
}

func (p *orphanRecallPlatform) IsMessageRecalled(ctx context.Context, replyCtx any) (bool, error) {
	if p.onRecall != nil {
		return p.onRecall(ctx, replyCtx)
	}
	return false, nil
}

func TestAgyACPEngineStopOrphanedQueueWaitsForOldForegroundLoopAndSettlement(t *testing.T) {
	wedgedEntered := make(chan struct{})
	releaseWedged := make(chan struct{})
	var wedgedOnce sync.Once
	var releaseWedgedOnce sync.Once
	unlockWedged := func() { releaseWedgedOnce.Do(func() { close(releaseWedged) }) }
	t.Cleanup(unlockWedged)

	recallEntered := make(chan struct{})
	releaseRecall := make(chan struct{})
	var recallOnce sync.Once
	var releaseRecallOnce sync.Once
	unlockRecall := func() { releaseRecallOnce.Do(func() { close(releaseRecall) }) }
	t.Cleanup(unlockRecall)

	p := &orphanRecallPlatform{
		scriptedReplyPlatform: &scriptedReplyPlatform{notify: make(chan struct{}, 32)},
		onSend: func(replyCtx, content string) {
			if replyCtx == "turn-1" && strings.Contains(content, "OrphanACPBlockTool") {
				wedgedOnce.Do(func() { close(wedgedEntered) })
				<-releaseWedged
			}
		},
		onRecall: func(_ context.Context, _ any) (bool, error) {
			recallOnce.Do(func() { close(recallEntered) })
			<-releaseRecall
			return false, nil
		},
	}

	pr, pw := io.Pipe()
	p1Written := make(chan json.RawMessage, 1)
	cancelWritten := make(chan struct{}, 1)
	p2Written := make(chan json.RawMessage, 1)

	var sessPtr atomic.Pointer[agyACPSession]
	var spawns atomic.Int32
	var cancelOnce sync.Once
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		scanner := bufio.NewScanner(pr)
		prompts := 0
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				continue
			}
			switch req.Method {
			case "session/prompt":
				prompts++
				idCopy := append(json.RawMessage(nil), req.ID...)
				switch prompts {
				case 1:
					p1Written <- idCopy
				case 2:
					p2Written <- idCopy
				}
			case "session/cancel":
				cancelOnce.Do(func() { close(cancelWritten) })
			}
		}
	}()

	ag := &scriptedACPUnitAgent{
		Agent: &Agent{workDir: t.TempDir(), model: "gemini-4-neon", effort: "high", mode: "default"},
		start: func(_ context.Context, _ string) (core.AgentSession, error) {
			if spawns.Add(1) > 1 {
				return nil, fmt.Errorf("unexpected second session spawn")
			}
			base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
			s := &agyACPSession{
				antigravitySession: base,
				effort:             "high",
				stdin:              pw,
				waiters:            make(map[string]chan agyACPReply),
				prompts:            make(map[string]*agyACPPrompt),
				permissions:        make(map[string]agyACPPermission),
				ready:              true,
			}
			s.chatID.Store("unit-session")
			sessPtr.Store(s)
			return s, nil
		},
	}

	e := core.NewEngine("acp-orphan-drain", ag, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Stop()
		_ = pw.Close()
		_ = pr.Close()
		<-scannerDone
	})

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "m1",
		Content:    "turn-1",
		ReplyCtx:   "turn-1",
	})
	var p1ID json.RawMessage
	select {
	case p1ID = <-p1Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 1 prompt was not written")
	}

	s := sessPtr.Load()
	toolUp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"title":         "OrphanACPBlockTool",
			},
		},
	})
	s.dispatchACP(toolUp)

	select {
	case <-wedgedEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 1 did not enter wedged platform send")
	}

	// msg2 fails initial TryLock while Turn 1 holds it, pausing inside MessageRecallDetector.
	msg2Done := make(chan struct{})
	go func() {
		defer close(msg2Done)
		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "m2",
			Content:    "turn-2-orphan",
			ReplyCtx:   "turn-2",
		})
	}()
	select {
	case <-recallEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("msg2 did not enter IsMessageRecalled pause window")
	}

	// /stop cancels Turn 1 and releases the busy lock before msg2 queues and retakes the lock via drainOrphanedQueue.
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "stop1",
			Content:    "/stop",
			ReplyCtx:   "turn-1",
		})
	}()
	select {
	case <-cancelWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("session/cancel was not written")
	}
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("/stop did not complete")
	}

	unlockRecall()
	select {
	case <-msg2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("msg2 ReceiveMessage did not finish")
	}

	// drainOrphanedQueue must wait for Turn 1's foreground loop to exit before writing prompt #2.
	select {
	case p2 := <-p2Written:
		t.Fatalf("Turn 2 prompt written before old foreground loop exited: %s", string(p2))
	case <-time.After(40 * time.Millisecond):
	}

	// Unblock Turn 1's foreground loop; prompt #2 must still wait for p1ID cancellation settlement.
	unlockWedged()
	select {
	case p2 := <-p2Written:
		t.Fatalf("Turn 2 prompt written before cancelled ACP turn settled: %s", string(p2))
	case <-time.After(40 * time.Millisecond):
	}

	// Now peer settles Turn 1's cancelled prompt; drainOrphanedQueue reuses the ACP transport for Turn 2.
	resp1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      p1ID,
		"result":  map[string]any{"stopReason": "cancelled"},
	})
	s.dispatchACP(resp1)

	var p2ID json.RawMessage
	select {
	case p2ID = <-p2Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 2 prompt was not written after settlement")
	}

	up, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "ORPHAN_ACP_REUSE_OK"},
			},
		},
	})
	s.dispatchACP(up)
	resp2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      p2ID,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(resp2)

	p.waitMatch(t, "turn-2", "ORPHAN_ACP_REUSE_OK", 2*time.Second)
	if spawns.Load() != 1 {
		t.Fatalf("StartSession calls = %d, want 1", spawns.Load())
	}
	for _, r := range p.snapshot() {
		if r.replyCtx == "turn-1" && strings.Contains(r.content, "ORPHAN_ACP_REUSE_OK") {
			t.Fatalf("Turn 2 event leaked to stale Turn 1 replyCtx: %+v", r)
		}
	}
}

type blockingWriteCloser struct {
	mu     sync.Mutex
	writes []string
}

func (b *blockingWriteCloser) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.writes = append(b.writes, string(p))
	b.mu.Unlock()
	return len(p), nil
}

func (b *blockingWriteCloser) Close() error { return nil }

func (b *blockingWriteCloser) snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.writes...)
}

func TestAgyACPCancelledReservedPrimaryPromptCannotWriteAfterCancel(t *testing.T) {
	writer := &blockingWriteCloser{}
	base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
	s := &agyACPSession{
		antigravitySession: base,
		effort:             "high",
		stdin:              writer,
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		idleTools:          make(map[string]struct{}),
		ready:              true,
	}
	s.chatID.Store("reserved-cancel-session")

	s.writeMu.Lock()
	sendErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- s.Send("reserved-primary-prompt", "m1", nil, nil)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		s.stateMu.Lock()
		reserved := len(s.prompts) == 1 && s.turnSequence == 1 && s.activeTurnSeq.Load() == 1
		s.stateMu.Unlock()
		if reserved {
			break
		}
		if time.Now().After(deadline) {
			s.writeMu.Unlock()
			t.Fatal("primary Send did not reserve turn before writeMu")
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancelErrCh := make(chan error, 1)
	go func() {
		cancelErrCh <- s.CancelTurn()
	}()

	deadline = time.Now().Add(2 * time.Second)
	for s.turnCancelledSeq.Load() < 1 {
		if time.Now().After(deadline) {
			s.writeMu.Unlock()
			t.Fatal("CancelTurn did not mark turnCancelledSeq")
		}
		time.Sleep(2 * time.Millisecond)
	}
	s.writeMu.Unlock()

	select {
	case err := <-cancelErrCh:
		if err != nil {
			t.Fatalf("CancelTurn failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CancelTurn did not return")
	}

	select {
	case err := <-sendErrCh:
		if err == nil || !strings.Contains(err.Error(), "active turn cancelled") {
			t.Fatalf("expected reserved primary Send to fail with active turn cancelled, got err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reserved primary Send did not return")
	}

	for _, w := range writer.snapshot() {
		if strings.Contains(w, "session/prompt") {
			t.Fatalf("cancelled primary prompt leaked session/prompt write after cancel: %s", w)
		}
	}
	if writes := writer.snapshot(); len(writes) != 1 || !strings.Contains(writes[0], "session/cancel") {
		t.Fatalf("expected only session/cancel write, got=%v", writes)
	}

	s.stateMu.Lock()
	remainingPrompts := len(s.prompts)
	timerLeft := s.turnTimer
	s.stateMu.Unlock()
	if remainingPrompts != 0 || timerLeft != nil {
		t.Fatalf("expected reserved prompt cleanup after rejected write, prompts=%d timer=%v", remainingPrompts, timerLeft)
	}
	if err := s.WaitCancelledTurnSettled(context.Background()); err != nil {
		t.Fatalf("WaitCancelledTurnSettled failed after rejected write cleanup: %v", err)
	}

	if err := s.Send("fresh-turn-after-cancel", "m2", nil, nil); err != nil {
		t.Fatalf("fresh Send after cancelled reservation failed: %v", err)
	}
	writes := writer.snapshot()
	if len(writes) != 2 || !strings.Contains(writes[1], "fresh-turn-after-cancel") {
		t.Fatalf("expected fresh prompt written after cancel, got=%v", writes)
	}
}

type gatedSendWithContextSession struct {
	*agyACPSession
	pauseOnce sync.Once
	entered   chan struct{}
	release   chan struct{}
}

func (g *gatedSendWithContextSession) SendWithContext(ctx context.Context, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	block := false
	g.pauseOnce.Do(func() {
		block = true
		close(g.entered)
	})
	if block {
		<-g.release
	}
	return g.agyACPSession.SendWithContext(ctx, prompt, messageID, images, files)
}

func TestAgyACPUnregisteredPrimarySendWithContextAbortsAfterCancel(t *testing.T) {
	t.Run("cancelled_context_before_registration", func(t *testing.T) {
		writer := &blockingWriteCloser{}
		base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
		s := &agyACPSession{
			antigravitySession: base,
			effort:             "high",
			stdin:              writer,
			waiters:            make(map[string]chan agyACPReply),
			prompts:            make(map[string]*agyACPPrompt),
			permissions:        make(map[string]agyACPPermission),
			ready:              true,
		}
		s.chatID.Store("unregistered-cancel-session")

		ctx, cancel := context.WithCancel(context.Background())
		s.stateMu.Lock()
		errCh := make(chan error, 1)
		go func() {
			errCh <- s.SendWithContext(ctx, "unregistered-primary", "m1", nil, nil)
		}()
		cancel()
		s.stateMu.Unlock()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled for unregistered SendWithContext, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("SendWithContext did not exit after cancel")
		}
		s.stateMu.Lock()
		prompts := len(s.prompts)
		seq := s.turnSequence
		s.stateMu.Unlock()
		if prompts != 0 || seq != 0 || len(writer.snapshot()) != 0 {
			t.Fatalf("unregistered SendWithContext mutated state or wrote stdin: prompts=%d seq=%d writes=%v", prompts, seq, writer.snapshot())
		}
	})

	t.Run("engine_stop_aborts_unregistered_primary_then_reuses", func(t *testing.T) {
		p := &scriptedReplyPlatform{notify: make(chan struct{}, 32)}
		pr, pw := io.Pipe()
		cancelWritten := make(chan struct{}, 1)
		p2Written := make(chan json.RawMessage, 1)
		var cancelOnce sync.Once
		var sawUnregisteredPrompt atomic.Bool
		var sessPtr atomic.Pointer[agyACPSession]
		var spawns atomic.Int32
		scannerDone := make(chan struct{})
		go func() {
			defer close(scannerDone)
			scanner := bufio.NewScanner(pr)
			for scanner.Scan() {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if json.Unmarshal(scanner.Bytes(), &req) != nil {
					continue
				}
				switch req.Method {
				case "session/cancel":
					cancelOnce.Do(func() { close(cancelWritten) })
				case "session/prompt":
					if strings.Contains(string(req.Params), "turn-1-unregistered") {
						sawUnregisteredPrompt.Store(true)
					} else if strings.Contains(string(req.Params), "turn-2-fresh") {
						p2Written <- append(json.RawMessage(nil), req.ID...)
					}
				}
			}
		}()

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlockSend := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(unlockSend)

		workDir := t.TempDir()
		sessionsFile := filepath.Join(t.TempDir(), "sessions.json")
		ag := &scriptedACPUnitAgent{
			Agent: &Agent{workDir: workDir, model: "gemini-4-neon", effort: "high", mode: "default"},
			start: func(_ context.Context, _ string) (core.AgentSession, error) {
				if spawns.Add(1) > 1 {
					return nil, fmt.Errorf("unexpected second session spawn")
				}
				base := newAntigravitySessionState(context.Background(), "agy", nil, workDir, "gemini-4-neon", "default", "", nil, 0)
				s := &agyACPSession{
					antigravitySession: base,
					effort:             "high",
					stdin:              pw,
					waiters:            make(map[string]chan agyACPReply),
					prompts:            make(map[string]*agyACPPrompt),
					permissions:        make(map[string]agyACPPermission),
					ready:              true,
				}
				s.chatID.Store("unregistered-engine-session")
				sessPtr.Store(s)
				return &gatedSendWithContextSession{
					agyACPSession: s,
					entered:       entered,
					release:       release,
				}, nil
			},
		}

		e := core.NewEngine("acp-unreg-stop", ag, []core.Platform{p}, sessionsFile, core.LangEnglish)
		e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = e.Stop()
			_ = pw.Close()
			_ = pr.Close()
			<-scannerDone
		})

		t1Done := make(chan struct{})
		go func() {
			defer close(t1Done)
			e.ReceiveMessage(p, &core.Message{
				SessionKey: "test:user1",
				Platform:   "test",
				MessageID:  "m1",
				Content:    "turn-1-unregistered",
				ReplyCtx:   "turn-1",
			})
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("Turn 1 did not enter SendWithContext")
		}

		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "stop1",
			Content:    "/stop",
			ReplyCtx:   "turn-1",
		})
		select {
		case <-cancelWritten:
		case <-time.After(2 * time.Second):
			t.Fatal("session/cancel was not written")
		}

		unlockSend()
		select {
		case <-t1Done:
		case <-time.After(2 * time.Second):
			t.Fatal("Turn 1 did not exit after /stop")
		}
		if sawUnregisteredPrompt.Load() {
			t.Fatal("cancelled unregistered Turn 1 prompt still wrote session/prompt after /stop")
		}

		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "m2",
			Content:    "turn-2-fresh",
			ReplyCtx:   "turn-2",
		})
		var p2ID json.RawMessage
		select {
		case p2ID = <-p2Written:
		case <-time.After(2 * time.Second):
			t.Fatal("Turn 2 prompt was not written after unregistered cancel")
		}

		s := sessPtr.Load()
		up, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": "unregistered-engine-session",
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "TURN2_AFTER_UNREG_OK"},
				},
			},
		})
		s.dispatchACP(up)
		resp2, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      p2ID,
			"result":  map[string]any{"stopReason": "end_turn"},
		})
		s.dispatchACP(resp2)
		p.waitMatch(t, "turn-2", "TURN2_AFTER_UNREG_OK", 2*time.Second)
	})
}

func TestAgyACPMidTurnBlockedWhenPermissionArrivesWhileWaitingForWriteMu(t *testing.T) {
	t.Run("pending_permission_arrives_while_waiting_for_writeMu", func(t *testing.T) {
		writer := &blockingWriteCloser{}
		base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
		s := &agyACPSession{
			antigravitySession: base,
			effort:             "high",
			asyncReplies:       make(chan any, 8),
			stdin:              writer,
			waiters:            make(map[string]chan agyACPReply),
			prompts:            make(map[string]*agyACPPrompt),
			permissions:        make(map[string]agyACPPermission),
			ready:              true,
		}
		s.chatID.Store("perm-writemu-session")
		s.prompts["p1"] = &agyACPPrompt{}
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)

		s.writeMu.Lock()
		midErrCh := make(chan error, 1)
		go func() {
			_, err := s.StartMidTurn(context.Background(), "mid-blocked-by-new-perm", "m-mid-1", nil, nil)
			midErrCh <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for {
			s.stateMu.Lock()
			registered := len(s.prompts) == 2
			s.stateMu.Unlock()
			if registered {
				break
			}
			if time.Now().After(deadline) {
				s.writeMu.Unlock()
				t.Fatal("StartMidTurn did not register before writeMu")
			}
			time.Sleep(2 * time.Millisecond)
		}

		permReq, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      88,
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "perm-writemu-session",
				"toolCall":  map[string]any{"name": "WriteMuRaceTool"},
				"options": []map[string]any{
					{"optionId": "opt-allow-88", "kind": "allow_once"},
				},
			},
		})
		s.dispatchACP(permReq)
		ev := nextAgyACPEvent(t, s, core.EventPermissionRequest)
		if ev.RequestID != "88" {
			s.writeMu.Unlock()
			t.Fatalf("unexpected permission RequestID=%q", ev.RequestID)
		}

		s.writeMu.Unlock()
		select {
		case err := <-midErrCh:
			if err == nil || !strings.Contains(err.Error(), "waiting for a permission") {
				t.Fatalf("expected StartMidTurn rejected when permission arrived before writeMu, got err=%v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("StartMidTurn did not return after writeMu release")
		}

		for _, w := range writer.snapshot() {
			if strings.Contains(w, "mid-blocked-by-new-perm") {
				t.Fatalf("rejected mid-turn prompt wrote before permission check: %s", w)
			}
		}
		s.stateMu.Lock()
		promptsAfterReject := len(s.prompts)
		s.stateMu.Unlock()
		if promptsAfterReject != 1 {
			t.Fatalf("prompts count = %d after writeMu permission reject, want 1", promptsAfterReject)
		}

		if err := s.RespondPermission(ev.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
			t.Fatalf("RespondPermission failed: %v", err)
		}
		if _, err := s.StartMidTurn(context.Background(), "mid-after-88", "m-mid-2", nil, nil); err != nil {
			t.Fatalf("expected StartMidTurn to succeed after permission reply, got err=%v", err)
		}
		writes := strings.Join(writer.snapshot(), "\n")
		if !strings.Contains(writes, "opt-allow-88") || !strings.Contains(writes, "mid-after-88") {
			t.Fatalf("expected permission reply and subsequent prompt in writes: %s", writes)
		}
	})

	t.Run("inflight_permission_arrives_while_waiting_for_writeMu", func(t *testing.T) {
		writer := &blockingWriteCloser{}
		base := newAntigravitySessionState(context.Background(), "agy", nil, t.TempDir(), "gemini-4-neon", "default", "", nil, 0)
		s := &agyACPSession{
			antigravitySession: base,
			effort:             "high",
			asyncReplies:       make(chan any, 8),
			stdin:              writer,
			waiters:            make(map[string]chan agyACPReply),
			prompts:            make(map[string]*agyACPPrompt),
			permissions:        make(map[string]agyACPPermission),
			ready:              true,
		}
		s.chatID.Store("perm-inflight-writemu-session")
		s.prompts["p1"] = &agyACPPrompt{}
		s.turnSequence = 1
		s.activeTurnSeq.Store(1)
		s.primaryWrittenSeq.Store(1)

		// Hold writeMu first so StartMidTurn passes the pre-registration check and waits on writeMu.
		s.writeMu.Lock()
		midErrCh := make(chan error, 1)
		go func() {
			_, err := s.StartMidTurn(context.Background(), "mid-while-inflight-89", "m-mid-inflight", nil, nil)
			midErrCh <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for {
			s.stateMu.Lock()
			registered := len(s.prompts) == 2
			s.stateMu.Unlock()
			if registered {
				break
			}
			if time.Now().After(deadline) {
				s.writeMu.Unlock()
				t.Fatal("StartMidTurn did not register before writeMu")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// While writeMu is still held, dispatch permission "89" and start RespondPermission
		// so it moves "89" from s.permissions into s.inflightPermissions and waits on writeMu.
		permReq, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      89,
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "perm-inflight-writemu-session",
				"toolCall":  map[string]any{"name": "InflightWriteMuTool"},
				"options": []map[string]any{
					{"optionId": "opt-allow-89", "kind": "allow_once"},
				},
			},
		})
		s.dispatchACP(permReq)
		ev := nextAgyACPEvent(t, s, core.EventPermissionRequest)

		respondErrCh := make(chan error, 1)
		go func() {
			respondErrCh <- s.RespondPermission(ev.RequestID, core.PermissionResult{Behavior: "allow"})
		}()

		deadline = time.Now().Add(2 * time.Second)
		for {
			s.permMu.Lock()
			inflight := s.inflightPermissions
			pending := len(s.permissions)
			s.permMu.Unlock()
			if inflight == 1 && pending == 0 {
				break
			}
			if time.Now().After(deadline) {
				s.writeMu.Unlock()
				t.Fatal("RespondPermission did not transition to inflightPermissions with permMu released")
			}
			time.Sleep(2 * time.Millisecond)
		}

		s.writeMu.Unlock()
		select {
		case err := <-respondErrCh:
			if err != nil {
				t.Fatalf("RespondPermission failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RespondPermission did not complete")
		}
		select {
		case err := <-midErrCh:
			if err != nil {
				if !strings.Contains(err.Error(), "waiting for a permission") {
					t.Fatalf("unexpected StartMidTurn error: %v", err)
				}
				for _, w := range writer.snapshot() {
					if strings.Contains(w, "mid-while-inflight-89") {
						t.Fatalf("rejected mid-turn prompt wrote while inflight permission was pending: %s", w)
					}
				}
			} else {
				// If RespondPermission won writeMu first, it must have finished writing opt-allow-89
				// and cleared inflightPermissions before StartMidTurn wrote.
				writes := writer.snapshot()
				allowIdx, midIdx := -1, -1
				for i, w := range writes {
					if allowIdx == -1 && strings.Contains(w, "opt-allow-89") {
						allowIdx = i
					}
					if midIdx == -1 && strings.Contains(w, "mid-while-inflight-89") {
						midIdx = i
					}
				}
				if allowIdx < 0 || midIdx < 0 || allowIdx >= midIdx {
					t.Fatalf("mid-turn wrote out of order before permission reply: allowIdx=%d midIdx=%d writes=%v", allowIdx, midIdx, writes)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("StartMidTurn did not return after writeMu release")
		}

		s.stateMu.Lock()
		promptsAfter := len(s.prompts)
		s.stateMu.Unlock()
		if promptsAfter < 1 {
			t.Fatalf("unexpected prompts count %d", promptsAfter)
		}

		if _, err := s.StartMidTurn(context.Background(), "mid-after-inflight-89", "m-mid-ok", nil, nil); err != nil {
			t.Fatalf("expected StartMidTurn to succeed after inflight reply completed, got err=%v", err)
		}
		allWrites := strings.Join(writer.snapshot(), "\n")
		if !strings.Contains(allWrites, "opt-allow-89") || !strings.Contains(allWrites, "mid-after-inflight-89") {
			t.Fatalf("expected permission reply and post-reply prompt in writes: %s", allWrites)
		}
	})
}

func TestAgyACPEngineStopOrphanedQueueClearsTurnCancelledAndRestoresBackground(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resultTxt string
		wantReply string
		wantBG    string
	}{
		{
			name:      "non_empty_result",
			resultTxt: "ORPHAN_ACP_NON_EMPTY_OK",
			wantReply: "ORPHAN_ACP_NON_EMPTY_OK",
			wantBG:    "ACP_BG_AFTER_NON_EMPTY",
		},
		{
			name:      "empty_result",
			resultTxt: "",
			wantReply: "(empty response)",
			wantBG:    "ACP_BG_AFTER_EMPTY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wedgedEntered := make(chan struct{})
			releaseWedged := make(chan struct{})
			var wedgedOnce, releaseWedgedOnce sync.Once
			unlockWedged := func() { releaseWedgedOnce.Do(func() { close(releaseWedged) }) }
			t.Cleanup(unlockWedged)

			recallEntered := make(chan struct{})
			releaseRecall := make(chan struct{})
			var recallOnce, releaseRecallOnce sync.Once
			unlockRecall := func() { releaseRecallOnce.Do(func() { close(releaseRecall) }) }
			t.Cleanup(unlockRecall)

			p := &orphanRecallPlatform{
				scriptedReplyPlatform: &scriptedReplyPlatform{notify: make(chan struct{}, 32)},
				onSend: func(replyCtx, content string) {
					if replyCtx == "turn-1" && strings.Contains(content, "OrphanClearBlockTool") {
						wedgedOnce.Do(func() { close(wedgedEntered) })
						<-releaseWedged
					}
				},
				onRecall: func(_ context.Context, _ any) (bool, error) {
					recallOnce.Do(func() { close(recallEntered) })
					<-releaseRecall
					return false, nil
				},
			}

			pr, pw := io.Pipe()
			p1Written := make(chan json.RawMessage, 1)
			cancelWritten := make(chan struct{}, 1)
			p2Written := make(chan json.RawMessage, 1)

			var sessPtr atomic.Pointer[agyACPSession]
			var spawns atomic.Int32
			var cancelOnce sync.Once
			scannerDone := make(chan struct{})
			go func() {
				defer close(scannerDone)
				scanner := bufio.NewScanner(pr)
				prompts := 0
				for scanner.Scan() {
					var req struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
					}
					if json.Unmarshal(scanner.Bytes(), &req) != nil {
						continue
					}
					switch req.Method {
					case "session/prompt":
						prompts++
						idCopy := append(json.RawMessage(nil), req.ID...)
						switch prompts {
						case 1:
							p1Written <- idCopy
						case 2:
							p2Written <- idCopy
						}
					case "session/cancel":
						cancelOnce.Do(func() { close(cancelWritten) })
					}
				}
			}()

			workDir := t.TempDir()
			ag := &scriptedACPUnitAgent{
				Agent: &Agent{workDir: workDir, model: "gemini-4-neon", effort: "high", mode: "default"},
				start: func(_ context.Context, _ string) (core.AgentSession, error) {
					if spawns.Add(1) > 1 {
						return nil, fmt.Errorf("unexpected second session spawn")
					}
					base := newAntigravitySessionState(context.Background(), "agy", nil, workDir, "gemini-4-neon", "default", "", nil, 0)
					s := &agyACPSession{
						antigravitySession: base,
						effort:             "high",
						stdin:              pw,
						waiters:            make(map[string]chan agyACPReply),
						prompts:            make(map[string]*agyACPPrompt),
						permissions:        make(map[string]agyACPPermission),
						ready:              true,
					}
					s.chatID.Store("unit-session")
					sessPtr.Store(s)
					return s, nil
				},
			}

			e := core.NewEngine("acp-orphan-clear-cancel", ag, []core.Platform{p}, "", core.LangEnglish)
			e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
			if err := e.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = e.Stop()
				_ = pw.Close()
				_ = pr.Close()
				<-scannerDone
			})

			e.ReceiveMessage(p, &core.Message{
				SessionKey: "test:user1",
				Platform:   "test",
				MessageID:  "m1",
				Content:    "turn-1",
				ReplyCtx:   "turn-1",
			})
			var p1ID json.RawMessage
			select {
			case p1ID = <-p1Written:
			case <-time.After(2 * time.Second):
				t.Fatal("Turn 1 prompt was not written")
			}

			s := sessPtr.Load()
			toolUp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "unit-session",
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"title":         "OrphanClearBlockTool",
					},
				},
			})
			s.dispatchACP(toolUp)

			select {
			case <-wedgedEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("Turn 1 did not wedge")
			}

			msg2Done := make(chan struct{})
			go func() {
				defer close(msg2Done)
				e.ReceiveMessage(p, &core.Message{
					SessionKey: "test:user1",
					Platform:   "test",
					MessageID:  "m2",
					Content:    "turn-2-orphan",
					ReplyCtx:   "turn-2",
				})
			}()
			select {
			case <-recallEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("msg2 did not enter IsMessageRecalled")
			}

			stopDone := make(chan struct{})
			go func() {
				defer close(stopDone)
				e.ReceiveMessage(p, &core.Message{
					SessionKey: "test:user1",
					Platform:   "test",
					MessageID:  "stop1",
					Content:    "/stop",
					ReplyCtx:   "turn-1",
				})
			}()
			select {
			case <-cancelWritten:
			case <-time.After(2 * time.Second):
				t.Fatal("session/cancel was not written")
			}
			select {
			case <-stopDone:
			case <-time.After(2 * time.Second):
				t.Fatal("/stop did not complete")
			}

			unlockRecall()
			select {
			case <-msg2Done:
			case <-time.After(2 * time.Second):
				t.Fatal("msg2 did not finish")
			}

			unlockWedged()
			resp1, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      p1ID,
				"result":  map[string]any{"stopReason": "cancelled"},
			})
			s.dispatchACP(resp1)

			var p2ID json.RawMessage
			select {
			case p2ID = <-p2Written:
			case <-time.After(2 * time.Second):
				t.Fatal("Turn 2 prompt was not written")
			}

			if tc.resultTxt != "" {
				up, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "unit-session",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": tc.resultTxt},
						},
					},
				})
				s.dispatchACP(up)
			}
			resp2, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      p2ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
			s.dispatchACP(resp2)

			p.waitMatch(t, "turn-2", tc.wantReply, 2*time.Second)

			// Verify unsolicited background delivery resumes cleanly after orphaned-queue completion
			// (requires state.eventsNeedResync == false and restored idle reader).
			s.emitACP(core.Event{Type: core.EventResult, Content: tc.wantBG, Done: true})
			p.waitMatch(t, "turn-2", tc.wantBG, 2*time.Second)
		})
	}
}

type retiringReaderPlatform struct {
	*scriptedReplyPlatform
	onSend func(replyCtx any, content string)
}

func (p *retiringReaderPlatform) Reply(ctx context.Context, replyCtx any, content string) error {
	return p.Send(ctx, replyCtx, content)
}

func (p *retiringReaderPlatform) Send(ctx context.Context, replyCtx any, content string) error {
	if p.onSend != nil {
		p.onSend(replyCtx, content)
	}
	return p.scriptedReplyPlatform.Send(ctx, replyCtx, content)
}

func TestAgyACPEngineStopWaitsForRetiringUnsolicitedReaderBeforeNextTurn(t *testing.T) {
	bgEntered := make(chan struct{})
	bgRelease := make(chan struct{})
	var bgOnce, bgRelOnce sync.Once
	unlockBG := func() { bgRelOnce.Do(func() { close(bgRelease) }) }
	t.Cleanup(unlockBG)

	p := &retiringReaderPlatform{
		scriptedReplyPlatform: &scriptedReplyPlatform{notify: make(chan struct{}, 32)},
		onSend: func(_ any, content string) {
			if strings.Contains(content, "BG_RETIRING_READER") {
				bgOnce.Do(func() { close(bgEntered) })
				<-bgRelease
			}
		},
	}

	pr, pw := io.Pipe()
	p1Written := make(chan json.RawMessage, 1)
	pAWritten := make(chan json.RawMessage, 1)
	pBWritten := make(chan json.RawMessage, 1)

	var sessPtr atomic.Pointer[agyACPSession]
	var spawns atomic.Int32
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				continue
			}
			if req.Method == "session/prompt" {
				idCopy := append(json.RawMessage(nil), req.ID...)
				paramsStr := string(req.Params)
				switch {
				case strings.Contains(paramsStr, "turn-1-init"):
					p1Written <- idCopy
				case strings.Contains(paramsStr, "turn-A-should-wait"):
					pAWritten <- idCopy
				case strings.Contains(paramsStr, "turn-B-clean-reuse"):
					pBWritten <- idCopy
				}
			}
		}
	}()

	workDir := t.TempDir()
	ag := &scriptedACPUnitAgent{
		Agent: &Agent{workDir: workDir, model: "gemini-4-neon", effort: "high", mode: "default"},
		start: func(_ context.Context, _ string) (core.AgentSession, error) {
			if spawns.Add(1) > 1 {
				return nil, fmt.Errorf("unexpected second session spawn")
			}
			base := newAntigravitySessionState(context.Background(), "agy", nil, workDir, "gemini-4-neon", "default", "", nil, 0)
			s := &agyACPSession{
				antigravitySession: base,
				effort:             "high",
				stdin:              pw,
				waiters:            make(map[string]chan agyACPReply),
				prompts:            make(map[string]*agyACPPrompt),
				permissions:        make(map[string]agyACPPermission),
				ready:              true,
			}
			s.chatID.Store("retiring-reader-session")
			sessPtr.Store(s)
			return s, nil
		},
	}

	e := core.NewEngine("acp-retiring-reader", ag, []core.Platform{p}, "", core.LangEnglish)
	e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Stop()
		_ = pw.Close()
		_ = pr.Close()
		<-scannerDone
	})

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "m1",
		Content:    "turn-1-init",
		ReplyCtx:   "turn-1",
	})
	var p1ID json.RawMessage
	select {
	case p1ID = <-p1Written:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 1 prompt was not written")
	}
	s := sessPtr.Load()
	up1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "retiring-reader-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "TURN1_DONE"},
			},
		},
	})
	s.dispatchACP(up1)
	resp1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      p1ID,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(resp1)
	p.waitMatch(t, "turn-1", "TURN1_DONE", 2*time.Second)

	s.emitACP(core.Event{Type: core.EventResult, Content: "BG_RETIRING_READER", Done: true})
	select {
	case <-bgEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("unsolicited reader did not enter blocked Send")
	}

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "mA",
		Content:    "turn-A-should-wait",
		ReplyCtx:   "turn-A",
	})
	time.Sleep(40 * time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		e.ReceiveMessage(p, &core.Message{
			SessionKey: "test:user1",
			Platform:   "test",
			MessageID:  "stopA",
			Content:    "/stop",
			ReplyCtx:   "turn-A",
		})
	}()

	select {
	case <-stopDone:
		t.Fatal("/stop returned while retiring unsolicited reader had not exited")
	case <-pAWritten:
		t.Fatal("Turn A wrote prompt while retiring unsolicited reader had not exited")
	case <-time.After(120 * time.Millisecond):
	}

	unlockBG()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("/stop did not exit after retiring reader exited")
	}
	p.waitMatch(t, "turn-A", "Execution stopped", 2*time.Second)

	e.ReceiveMessage(p, &core.Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "mB",
		Content:    "turn-B-clean-reuse",
		ReplyCtx:   "turn-B",
	})
	var pBID json.RawMessage
	select {
	case pBID = <-pBWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn B prompt was not written after /stop")
	}

	upB, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "retiring-reader-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "TURN_B_SOLE_RESULT"},
			},
		},
	})
	s.dispatchACP(upB)
	respB, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      pBID,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(respB)

	p.waitMatch(t, "turn-B", "TURN_B_SOLE_RESULT", 2*time.Second)
	select {
	case <-pAWritten:
		t.Fatal("cancelled Turn A unexpectedly wrote session/prompt")
	default:
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("StartSession count = %d, want 1 (clean reuse after retiring reader exited)", got)
	}
}

func TestAgyACPCloudWebSameConnTextAllowBlockedStdinCanStopAndRecover(t *testing.T) {
	origPermTimeout := agyACPPermissionWriteTimeout
	agyACPPermissionWriteTimeout = 120 * time.Millisecond
	t.Cleanup(func() { agyACPPermissionWriteTimeout = origPermTimeout })

	enteredWrite := make(chan struct{})
	var sessionCount atomic.Int32
	h := startAgyCloudWebHarnessWithWrap(t, func(acp *agyACPSession) core.AgentSession {
		if sessionCount.Add(1) == 1 {
			acp.stdin = &notifyLargeWriteCloser{
				WriteCloser: acp.stdin,
				entered:     enteredWrite,
			}
		}
		return acp
	})

	triggerPath := filepath.Join(t.TempDir(), "emit_perm")
	h.send(map[string]any{"type": "message", "content": "block-stdin-then-permission:" + triggerPath})
	firstACP := waitActiveAgyACPSession(t, h.agent, 1, 5*time.Second)
	h.waitReply("run_command", 5*time.Second)

	// Fill the stdin pipe with a large /ps payload so writeMu stays held inside stdin.Write.
	h.send(map[string]any{"type": "message", "content": "/ps " + strings.Repeat("x", 2*1024*1024)})
	select {
	case <-enteredWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("mid-turn write did not reach blocked stdin.Write")
	}
	time.Sleep(25 * time.Millisecond)

	// Have the child emit a permission request on stdout while still ignoring stdin.
	if err := os.WriteFile(triggerPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitReply("stuck perm", 5*time.Second)

	// Send text "allow" and "/stop" over the same WebSocket. RespondPermission must fail
	// cleanly within agyACPPermissionWriteTimeout so /stop is read and processed promptly.
	// Either /stop interrupts the active turn first ("Execution stopped"), or the
	// permission-reply write timeout retires the transport before /stop executes
	// ("No execution in progress").
	h.send(map[string]any{"type": "message", "content": "allow"})
	h.send(map[string]any{"type": "message", "content": "/stop"})
	stopReply := h.waitAnyReply([]string{"Execution stopped", "No execution in progress"}, 3*time.Second)

	retireDeadline := time.Now().Add(3 * time.Second)
	var retired bool
	for time.Now().Before(retireDeadline) {
		firstACP.stateMu.Lock()
		retired = !firstACP.Alive() && firstACP.transportFailed
		firstACP.stateMu.Unlock()
		if retired {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !retired {
		t.Fatalf("blocked ACP transport was not retired after allow+/stop (alive=%v, stopReply=%q)", firstACP.Alive(), stopReply)
	}

	h.send(map[string]any{"type": "message", "content": "alive"})
	h.waitReply("ALIVE8767", 5*time.Second)
	if sessionCount.Load() < 2 {
		t.Fatalf("expected recovery turn to start a replacement ACP session, got %d sessions", sessionCount.Load())
	}
	if got := h.conns.Load(); got != 1 {
		t.Fatalf("ws connections = %d, want 1", got)
	}
}

func TestAgyACPPrimaryPromptSerializedBeforeMidTurn(t *testing.T) {
	t.Run("unit_primary_serialized_before_midturn", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		var writtenMu sync.Mutex
		var writtenTexts []string
		firstWritten := make(chan struct{}, 1)
		secondWritten := make(chan struct{}, 1)

		go func() {
			scanner := bufio.NewScanner(pr)
			for scanner.Scan() {
				var req struct {
					Method string `json:"method"`
					Params struct {
						Prompt []struct {
							Text string `json:"text"`
						} `json:"prompt"`
					} `json:"params"`
				}
				if json.Unmarshal(scanner.Bytes(), &req) != nil || req.Method != "session/prompt" || len(req.Params.Prompt) == 0 {
					continue
				}
				text := req.Params.Prompt[0].Text
				writtenMu.Lock()
				writtenTexts = append(writtenTexts, text)
				n := len(writtenTexts)
				writtenMu.Unlock()
				switch n {
				case 1:
					select {
					case firstWritten <- struct{}{}:
					default:
					}
				case 2:
					select {
					case secondWritten <- struct{}{}:
					default:
					}
				}
			}
		}()

		s := newUnitAgyACPSession()
		s.stdin = pw
		t.Cleanup(func() {
			s.cancel()
			s.closeStdin()
		})

		atPreWrite := make(chan struct{})
		releasePreWrite := make(chan struct{})
		var preOnce, releaseOnce sync.Once
		unlockPre := func() { releaseOnce.Do(func() { close(releasePreWrite) }) }
		t.Cleanup(unlockPre)
		s.testBeforePrimaryPromptWrite = func() {
			preOnce.Do(func() { close(atPreWrite) })
			<-releasePreWrite
		}

		primaryDone := make(chan error, 1)
		go func() {
			primaryDone <- s.SendWithContext(context.Background(), "PRIMARY_FIRST", "m-pri", nil, nil)
		}()

		select {
		case <-atPreWrite:
		case <-time.After(2 * time.Second):
			t.Fatal("primary prompt did not reach pre-write pause after registering in prompts")
		}

		// Primary is registered in s.prompts and stateMu is released, but primary has
		// not yet acquired writeMu or written to stdin. Both StartMidTurn and Send must reject.
		if _, err := s.StartMidTurn(context.Background(), "MID_RACE_BEFORE_PRIMARY", "m-mid-early", nil, nil); err == nil {
			t.Fatal("expected StartMidTurn to be rejected before primary prompt wrote to stdin")
		}
		if err := s.SendWithContext(context.Background(), "SEND_RACE_BEFORE_PRIMARY", "m-send-early", nil, nil); err == nil {
			t.Fatal("expected direct Send to be rejected before primary prompt wrote to stdin")
		}
		writtenMu.Lock()
		earlyCount := len(writtenTexts)
		writtenMu.Unlock()
		if earlyCount != 0 {
			t.Fatalf("expected 0 writes before primary released, got %v", writtenTexts)
		}

		unlockPre()
		select {
		case err := <-primaryDone:
			if err != nil {
				t.Fatalf("primary SendWithContext failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("primary SendWithContext did not finish")
		}
		select {
		case <-firstWritten:
		case <-time.After(2 * time.Second):
			t.Fatal("primary prompt not observed on pipe")
		}

		if _, err := s.StartMidTurn(context.Background(), "MIDTURN_AFTER_PRIMARY", "m-mid-ok", nil, nil); err != nil {
			t.Fatalf("expected StartMidTurn to succeed after primary wrote to stdin, got %v", err)
		}
		select {
		case <-secondWritten:
		case <-time.After(2 * time.Second):
			t.Fatal("mid-turn prompt not observed on pipe after primary")
		}

		writtenMu.Lock()
		gotOrder := append([]string(nil), writtenTexts...)
		writtenMu.Unlock()
		if len(gotOrder) != 2 || gotOrder[0] != "PRIMARY_FIRST" || gotOrder[1] != "MIDTURN_AFTER_PRIMARY" {
			t.Fatalf("prompt write order = %v, want [PRIMARY_FIRST MIDTURN_AFTER_PRIMARY]", gotOrder)
		}
	})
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
			settledTimer, settledDeadline := s.turnTimer, s.turnDeadline
			s.stateMu.Unlock()
			if settledTimer != nil || !settledDeadline.IsZero() {
				t.Fatalf("expected no hardcoded settlement deadline before p1 activity, got timer=%v deadline=%v", settledTimer != nil, settledDeadline)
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
			restoredTimer, restoredDeadline := s.turnTimer, s.turnDeadline
			s.stateMu.Unlock()
			if restoredTimer != nil || !restoredDeadline.IsZero() {
				t.Fatalf("expected no hardcoded turn timeout after %s confirmation when unconfigured, got timer=%v deadline=%v", tc.name, restoredTimer != nil, restoredDeadline)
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
		turnTimer, turnDeadline := s.turnTimer, s.turnDeadline
		s.stateMu.Unlock()
		if turnTimer != nil || !turnDeadline.IsZero() {
			t.Fatalf("non-turn updates armed unexpected turn deadline: timer=%v deadline=%v", turnTimer != nil, turnDeadline)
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
		if remaining <= 0 || remaining > agyACPCancelSettlementTimeout {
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
