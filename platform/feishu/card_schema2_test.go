package feishu

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// collapsible_panel is a Card 2.0 (schema 2.0) element. Rendering it into a
// legacy-schema card gets rejected by Feishu (code 230099, ErrMsg invalid
// padding) — production lost compaction summaries this way.
func TestRenderCard_CollapsibleUsesSchema2(t *testing.T) {
	card := &core.Card{
		Elements: []core.CardElement{
			core.CardCollapsible{
				Title: "✅ Context compressed · 128.0k → 45.0k (1/2)",
				Elements: []core.CardElement{
					core.CardMarkdown{Content: "summary body"},
				},
			},
		},
	}
	out := renderCard(card, "")
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("renderCard produced invalid JSON: %v", err)
	}
	if schema, _ := m["schema"].(string); schema != "2.0" {
		t.Errorf("schema = %v, want 2.0 (collapsible_panel is a schema-2.0 element)", m["schema"])
	}
	body, ok := m["body"].(map[string]any)
	if !ok {
		t.Fatalf("missing body object: %v", m)
	}
	elems, ok := body["elements"].([]any)
	if !ok || len(elems) == 0 {
		t.Fatalf("missing body.elements: %v", m["body"])
	}
	first, _ := elems[0].(map[string]any)
	if first["tag"] != "collapsible_panel" {
		t.Errorf("body.elements[0].tag = %v, want collapsible_panel", first["tag"])
	}
}

// Cards without collapsible panels keep the legacy schema unchanged.
func TestRenderCard_LegacyCardStaysLegacy(t *testing.T) {
	card := &core.Card{
		Elements: []core.CardElement{
			core.CardMarkdown{Content: "plain body"},
		},
	}
	out := renderCard(card, "")
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, ok := m["schema"]; ok {
		t.Errorf("legacy card unexpectedly carries schema field: %v", m["schema"])
	}
	if !strings.Contains(out, "plain body") {
		t.Errorf("body lost: %s", out)
	}
}

