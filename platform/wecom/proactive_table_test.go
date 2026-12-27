package wecom

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWSProactiveSendRepeatsTableHeaderOnEveryPage(t *testing.T) {
	f := newWSQuotaFixture(t, quotaOptions(100, 500))
	const header = "| 事项 | 变化 | 当前状态 |\n|---|---|---|"
	var rows strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&rows, "| 测试项%d | 本周测试计数增加 | 这是用于复现长表格拆分的说明文字，预期每条消息中的表格都保持可读。 |\n", i)
	}
	text := "## 测试通知\n\n" + header + "\n" + rows.String()
	if err := f.p.Send(context.Background(), wsQuotaContext("group", "u1"), text); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var got strings.Builder
	pages := 0
	for _, frame := range f.frames {
		if frame.Cmd != "aibot_send_msg" {
			continue
		}
		var body struct{ Markdown struct{ Content string } }
		if err := json.Unmarshal(frame.Body, &body); err != nil {
			t.Fatal(err)
		}
		page := body.Markdown.Content
		pages++
		if len(page) > 2000 || !utf8.ValidString(page) {
			t.Errorf("page %d: invalid UTF-8 or oversized (%d bytes)", pages, len(page))
		}
		if pages == 1 {
			page = strings.TrimPrefix(page, "## 测试通知\n\n")
		}
		rest, ok := strings.CutPrefix(page, header+"\n")
		if !ok || rest == "" {
			t.Fatalf("page %d must have a header and at least one row", pages)
		}
		if !strings.HasSuffix(rest, "|\n") {
			t.Fatalf("page %d split a row", pages)
		}
		got.WriteString(rest)
	}
	if pages < 2 || got.String() != rows.String() {
		t.Fatalf("expected all rows in order over multiple pages, got %d pages: %q", pages, got.String())
	}
}

func TestSplitProactiveMarkdown_TableBoundaries(t *testing.T) {
	const header = "Name | Result\n:---|---:\n"
	const row = "测试 | a\\|b and `c|d`\n"
	limit := len(header + row)
	const intro = "Before\n"
	const end = "After"
	got := splitProactiveMarkdown(intro+header+row+row+end, limit)
	want := []string{intro, header + row, header + row, end}
	if !slices.Equal(got, want) {
		t.Fatalf("pages = %q, want %q", got, want)
	}
}

func TestSplitProactiveMarkdown_OversizedRow(t *testing.T) {
	const header = "| 项目 | 内容 |\n|---|---|\n"
	const first = "| A | first |\n"
	const last = "| C | last |"
	const limit = 68
	value := strings.Repeat("长文本", 25)
	pages := splitProactiveMarkdown(header+first+"| B | "+value+" |\n"+last, limit)
	for _, page := range pages {
		if len(page) > limit || !utf8.ValidString(page) || strings.TrimSpace(page) == "" {
			t.Fatalf("invalid page %q", page)
		}
	}
	if got, want := strings.Join(pages, ""), header+first+"- 项目: B\n- 内容: "+value+"\n"+header+last; got != want {
		t.Fatalf("lost or replayed row: %q, want %q", got, want)
	}
}

func TestSplitProactiveMarkdown_MultipleTablesAndEscapedPipes(t *testing.T) {
	const h1 = "| Name | `a|b` |\n| --- | --- |\n"
	const h2 = "Name | Result\n---|---\n"
	const row = "| x | value |\n"
	const limit = 76
	first := h1 + row + row + row
	second := h2 + strings.Repeat("foo | bar\n", 10)
	pages := splitProactiveMarkdown(first+"\n"+second, limit)
	for _, page := range pages {
		if len(page) > limit || strings.TrimSpace(page) == "" {
			t.Fatalf("invalid page %q", page)
		}
		if strings.Contains(page, "foo | bar") && !strings.Contains(page, h2) {
			t.Fatalf("missing second header: %q", page)
		}
	}
	if got := tableRowCells("| a\\|b | `x|y` | | last |"); !slices.Equal(got, []string{"a\\|b", "`x|y`", "", "last"}) {
		t.Fatalf("bad cells: %q", got)
	}
}

func TestSplitProactiveMarkdown_PreservesOtherMessages(t *testing.T) {
	const table = "| a | b |\n|---|---|\n| hello | world |\n"
	for _, text := range []string{
		"````md\n```\n" + table + "````", "~~~\n" + table + "~~~",
		strings.Repeat("plain|text with no table\n", 10), "a|b\n---|---|---\nx|y\n" + strings.Repeat("hello", 10),
		"test\n" + strings.Repeat("plain text", 20),
	} {
		if got, want := splitProactiveMarkdown(text, 24), splitByBytes(text, 24); !slices.Equal(got, want) {
			t.Errorf("changed ordinary split for %q: got %q, want %q", text, got, want)
		}
	}
	if got := splitProactiveMarkdown(table, 2000); !slices.Equal(got, []string{table}) {
		t.Errorf("short table changed: %q", got)
	}
}
