package claudecode

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestHandleToolResultEmitsEventWithToolName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}

	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"id": "m1",
			"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "echo hi"}},
			},
		},
	})
	use := <-cs.events
	if use.Type != core.EventToolUse || use.ToolUseID != "toolu_1" {
		t.Fatalf("tool_use = %+v", use)
	}

	cs.handleUser(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "hello\nworld"},
			},
		},
	})
	res := <-cs.events
	if res.Type != core.EventToolResult || res.ToolUseID != "toolu_1" || res.ToolName != "Bash" {
		t.Fatalf("tool_result = %+v, want id/name paired", res)
	}
	if res.ToolResult != "hello\nworld" {
		t.Fatalf("tool result = %q", res.ToolResult)
	}
	if res.ToolSuccess == nil || !*res.ToolSuccess || res.ToolStatus != "completed" {
		t.Fatalf("success/status = %+v/%q", res.ToolSuccess, res.ToolStatus)
	}
}

func TestHandleToolResultBlockArrayAndError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}

	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"id": "m1",
			"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_2", "name": "Read", "input": map[string]any{"file_path": "/tmp/x"}},
			},
		},
	})
	<-cs.events

	cs.handleUser(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_2", "is_error": true, "content": []any{
					map[string]any{"type": "text", "text": "password=secret\nboom"},
					map[string]any{"type": "image", "source": map[string]any{}},
				}},
			},
		},
	})
	res := <-cs.events
	if res.ToolSuccess == nil || *res.ToolSuccess || res.ToolStatus != "failed" {
		t.Fatalf("error result = %+v/%q, want failed", res.ToolSuccess, res.ToolStatus)
	}
	if strings.Contains(res.ToolResult, "secret") {
		t.Fatalf("tool result leaked a secret: %q", res.ToolResult)
	}
	if !strings.Contains(res.ToolResult, "password=***") || !strings.Contains(res.ToolResult, "[image]") {
		t.Fatalf("tool result = %q, want redacted text and image marker", res.ToolResult)
	}
}

func TestHandleToolResultUnknownIDStillEmits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}

	cs.handleUser(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "missing", "content": "ok"},
			},
		},
	})
	res := <-cs.events
	if res.Type != core.EventToolResult || res.ToolUseID != "missing" || res.ToolName != "" {
		t.Fatalf("unpaired result = %+v", res)
	}
}
