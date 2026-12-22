package feishu

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestProgressCards_ShowStepTimestamps(t *testing.T) {
	for _, kind := range []core.ProgressCardEntryKind{
		core.ProgressEntryInfo, core.ProgressEntryThinking, core.ProgressEntryToolUse,
		core.ProgressEntryToolResult, core.ProgressEntryError,
	} {
		t.Run(string(kind), func(t *testing.T) {
			var item core.ProgressCardEntry
			if err := json.Unmarshal([]byte(`{"text":"pwd","tool":"Bash","timestamp":"2026-10-23T14:03:07+08:00"}`), &item); err != nil {
				t.Fatal(err)
			}
			item.Kind = kind
			if got := progressRowContent(t, renderProgressEntryElement(item, "en")); !strings.HasPrefix(got, "14:03:07 · ") {
				t.Fatalf("progress row should start with its occurrence time: %q", got)
			}
		})
	}
	for _, kind := range []core.ToolStepKind{core.ToolStepKindTool, core.ToolStepKindThinking} {
		t.Run("rich_"+string(kind), func(t *testing.T) {
			var step core.ToolStep
			if err := json.Unmarshal([]byte(`{"Name":"Bash","Summary":"pwd","Timestamp":"2026-10-23T14:03:07+08:00"}`), &step); err != nil {
				t.Fatal(err)
			}
			step.Kind = kind
			if got := progressRowContent(t, richStepElement(step)); !strings.HasPrefix(got, "14:03:07 · ") {
				t.Fatalf("rich row should start with its occurrence time: %q", got)
			}
			if fallback := compactRichFallbackMarkdown([]core.ToolStep{step}); !strings.Contains(fallback, "\n- 14:03:07 · ") {
				t.Fatalf("oversize card fallback row should start with its occurrence time: %q", fallback)
			}
		})
	}
}

// progressRowContent returns the visible text of a rendered progress row,
// which sits either on the element itself or on its text child.
func progressRowContent(t *testing.T, elem map[string]any) string {
	t.Helper()
	if content, ok := elem["content"].(string); ok {
		return content
	}
	if text, ok := elem["text"].(map[string]any); ok {
		if content, ok := text["content"].(string); ok {
			return content
		}
	}
	t.Fatalf("progress row has no text content: %+v", elem)
	return ""
}

func TestProgressCards_LegacyStepsDoNotInventTimestamps(t *testing.T) {
	if got := renderProgressEntryElement(core.ProgressCardEntry{Text: "legacy"}, "en")["content"]; got != "legacy" {
		t.Fatalf("legacy progress content = %v, want legacy", got)
	}
	step := core.ToolStep{Kind: core.ToolStepKindThinking, Summary: "legacy"}
	text := richStepElement(step)["text"].(map[string]any)
	if text["content"] != "legacy" {
		t.Fatalf("legacy rich content = %v, want legacy", text["content"])
	}
}
