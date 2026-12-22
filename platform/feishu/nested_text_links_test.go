package feishu

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestQuotedCardNestedMarkdownLinks(t *testing.T) {
	const div = `{"tag":"div","property":{"text":{"tag":"markdown","property":{"elements":[%s]}}}}`
	const plain = `{"tag":"plain_text","property":{"content":"任务名称："}}`
	const link = `{"tag":"link","property":{"content":%q,"url":{"url":%q}}}`
	rows := []string{`{"tag":"div","property":{"text":{"tag":"plain_text","property":{"content":"priority: D4"}}}}`}
	want := []string{"priority: D4"}
	for i, label := range []string{"sample.job", "任务列表", "实例列表", "日志"} {
		url := fmt.Sprintf("https://example.com/jobs/%d?task=12&filter=a%%2Fb%%26c&value=x+y#log", i)
		body := fmt.Sprintf(link, label, url)
		text := "[" + label + "](" + url + ")"
		if i == 0 {
			body = plain + "," + body
			text = "任务名称：" + text
		}
		rows = append(rows, fmt.Sprintf(div, body))
		want = append(want, text)
	}
	raw, err := json.Marshal(map[string]string{"json_card": `{"body":{"elements":[` + strings.Join(rows, ",") + `]}}`})
	if err != nil {
		t.Fatal(err)
	}
	if got := extractInteractiveCardText(string(raw)); got != strings.Join(want, "\n") {
		t.Fatalf("unexpected card text %q", got)
	}
}

func TestNestedCardTextVariants(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"direct", `{"tag":"markdown","elements":[{"tag":"a","text":"log","href":"https://example.com/log"}]}`, "[log](https://example.com/log)"},
		{"no_duplicate", `{"content":"log","property":{"elements":[{"tag":"link","content":"log","url":"https://example.com/log"}]}}`, "[log](https://example.com/log)"},
		{"unsupported", `{"property":{"content":"summary","elements":[{"tag":"chart"}]}}`, "summary"},
		{"inline", `{"property":{"elements":[{"tag":"plain_text","content":"A "},{"tag":"link","content":"B","url":"https://example.com/"},{"tag":"plain_text","content":" C"}]}}`, "A [B](https://example.com/) C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cardTextContent(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
