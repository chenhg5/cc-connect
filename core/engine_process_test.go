package core

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func newUnifiedProcessTest(t *testing.T, p Platform) (*Engine, *interactiveState, *Session, *turnCard, string) {
	t.Helper()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangChinese)
	t.Cleanup(e.cancel)
	e.display.CardMode = "unified"
	e.display.ThinkingMessages = true
	e.display.ToolResultMessages = true
	e.display.ThinkingMaxLen = 80
	e.display.ToolResultMaxLen = 160
	e.display.CardMaxRows = 40
	e.display.CardMaxBytes = 20000
	e.display.ProcessAttachment = false

	sessionKey := "feishu:user-unified-process"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	tc := newTurnCard(e, p, "ctx", sessionKey)
	tc.SetUnified(true)
	tc.mu.Lock()
	tc.cardStarted = true
	tc.visible = true
	tc.mu.Unlock()
	state := &interactiveState{
		agentSession: agentSession,
		platform:     p,
		replyCtx:     "ctx",
		taskCard:     tc,
	}
	e.interactiveStates[sessionKey] = state
	return e, state, session, tc, sessionKey
}

func TestProcessInteractiveEventsUnifiedThinkingAndToolResult(t *testing.T) {
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e, state, session, tc, sessionKey := newUnifiedProcessTest(t, p)
	agentSession := state.agentSession.(*controllableAgentSession)

	agentSession.events <- Event{Type: EventThinking, Content: "先确认工具结果链路。\n第二行不展示"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolUseID: "toolu_1", ToolInput: "node scripts/check.js"}
	agentSession.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolUseID: "toolu_1", ToolResult: "hello\nworld", ToolSuccess: boolPtr(true), ToolStatus: "completed"}
	agentSession.events <- Event{Type: EventText, Content: "结论：完成。"}
	agentSession.events <- Event{Type: EventResult, Content: "结论：完成。", Done: true}

	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, state.replyCtx)

	tc.mu.Lock()
	rows := append([]CardCollapsibleRow(nil), tc.process...)
	body := tc.body
	tc.mu.Unlock()

	var thinking, tool *CardCollapsibleRow
	for i := range rows {
		switch rows[i].Name {
		case "✦":
			thinking = &rows[i]
		case "Bash":
			tool = &rows[i]
		}
	}
	if thinking == nil || !strings.Contains(thinking.Text, "先确认工具结果链路") {
		t.Fatalf("thinking row = %+v, want the snippet", thinking)
	}
	if tool == nil || tool.Status != "done" || !strings.Contains(tool.Text, "↳ hello") {
		t.Fatalf("tool row = %+v, want done with the result digest", tool)
	}
	if !strings.Contains(body, "完成") {
		t.Fatalf("body = %q, want the conclusion", body)
	}
}

func TestProcessInteractiveEventsUnifiedThinkingHiddenButRecorded(t *testing.T) {
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e, state, session, tc, sessionKey := newUnifiedProcessTest(t, p)
	e.display.ThinkingMessages = false
	agentSession := state.agentSession.(*controllableAgentSession)

	agentSession.events <- Event{Type: EventThinking, Content: "hidden thinking"}
	agentSession.events <- Event{Type: EventText, Content: "结论：好。"}
	agentSession.events <- Event{Type: EventResult, Content: "结论：好。", Done: true}

	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, state.replyCtx)

	tc.mu.Lock()
	defer tc.mu.Unlock()
	for _, row := range tc.process {
		if row.Name == "✦" {
			t.Fatalf("thinking row must be hidden when thinking_messages=false: %+v", row)
		}
	}
}

type attachmentStubPlatform struct {
	taskCardStubPlatform
	mu    sync.Mutex
	files []FileAttachment
}

func (p *attachmentStubPlatform) SendFile(_ context.Context, _ any, file FileAttachment) error {
	p.mu.Lock()
	p.files = append(p.files, file)
	p.mu.Unlock()
	return nil
}

func (p *attachmentStubPlatform) firstFile(t *testing.T) FileAttachment {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		p.mu.Lock()
		if len(p.files) > 0 {
			file := p.files[0]
			p.mu.Unlock()
			return file
		}
		p.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("process attachment was not sent")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProcessInteractiveEventsUnifiedProcessAttachment(t *testing.T) {
	p := &attachmentStubPlatform{taskCardStubPlatform: taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}}
	e, state, session, tc, sessionKey := newUnifiedProcessTest(t, p)
	e.display.ProcessAttachment = true
	agentSession := state.agentSession.(*controllableAgentSession)

	agentSession.events <- Event{Type: EventThinking, Content: "排查思路"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolUseID: "toolu_1", ToolInput: "node check.js"}
	agentSession.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolUseID: "toolu_1", ToolResult: "line1\nline2", ToolSuccess: boolPtr(true), ToolStatus: "completed"}
	agentSession.events <- Event{Type: EventText, Content: "结论：完成。"}
	agentSession.events <- Event{Type: EventResult, Content: "结论：完成。", Done: true}

	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, state.replyCtx)

	file := p.firstFile(t)
	if !strings.HasPrefix(file.FileName, "cc-connect-process-") || !strings.HasSuffix(file.FileName, ".md") {
		t.Fatalf("attachment name = %q", file.FileName)
	}
	if file.MimeType != "text/markdown" {
		t.Fatalf("mime = %q", file.MimeType)
	}
	body := string(file.Data)
	for _, want := range []string{"排查思路", "🔧 Bash", "line1", "结论：完成"} {
		if !strings.Contains(body, want) {
			t.Errorf("attachment missing %q:\n%s", want, body)
		}
	}

	tc.mu.Lock()
	note := tc.attachmentNote
	tc.mu.Unlock()
	if note != file.FileName {
		t.Fatalf("card note = %q, want %q", note, file.FileName)
	}
}
