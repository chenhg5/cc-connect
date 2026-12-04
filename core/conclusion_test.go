package core

import (
	"strings"
	"testing"
)

func TestSplitAtConclusion(t *testing.T) {
	marker := ConclusionMarker
	cases := []struct {
		name        string
		in          string
		wantProcess string
		wantAnswer  string
	}{
		{"marker in middle", "查了日志\n发现 NPE\n\n" + marker + "\n**结论：** 是空指针\n依据…", "查了日志\n发现 NPE", "**结论：** 是空指针\n依据…"},
		{"marker first line", marker + "\n结论内容", "", "结论内容"},
		{"marker at end ignored", "过程\n" + marker, "", "过程\n" + marker},
		{"marker with quotes", "过程\n> " + marker + "\n答案", "过程", "答案"},
		{"missing closing bracket", "过程\n<--- 结论 ---\n答案", "过程", "答案"},
		{"missing leading bracket", "过程\n--- 结论 --->\n答案", "过程", "答案"},
		{"missing both brackets", "过程\n--- 结论 ---\n答案", "过程", "答案"},
		{"glued marker", "过程<--- 结论 --->答案", "过程", "答案"},
		{"marker in inline code ignored", "说明 `" + marker + "` 只是标记\n真正答案", "", "说明 `" + marker + "` 只是标记\n真正答案"},
		{"marker in fenced code ignored", "```\n" + marker + "\n```\n答案", "", "```\n" + marker + "\n```\n答案"},
		{"real marker after inline mention", "说明 `" + marker + "` 用法\n过程\n" + marker + "\n答案", "说明 `" + marker + "` 用法\n过程", "答案"},
		{"fallback to 结论 line", "过程 A\n过程 B\n结论：答案", "过程 A\n过程 B", "结论：答案"},
		{"inline conclusion", "过程一。过程二。结论：答案。", "过程一。过程二。", "结论：答案。"},
		{"inline conclusion after semicolon", "过程；结论：答案", "过程；", "结论：答案"},
		{"inline non-boundary ignored", "这就可以得出结论：答案", "", "这就可以得出结论：答案"},
		{"fallback bold 结论", "过程\n**结论**：答案", "过程", "**结论**：答案"},
		{"fallback bold colon inside", "过程\n**结论：** 答案", "过程", "**结论：** 答案"},
		{"bold conclusion spanning the sentence", "过程 A\n**结论：这是答案**\n依据", "过程 A", "**结论：这是答案**\n依据"},
		{"inline bold conclusion", "过程。**结论：答案**", "过程。", "**结论：答案**"},
		{"fallback label with spaces", "过程\n结论 ：答案", "过程", "结论 ：答案"},
		{"fallback heading", "过程\n### 结论\n答案", "过程", "### 结论\n答案"},
		{"inline after fullwidth colon", "叙述（带 traceId）：结论：答案", "叙述（带 traceId）：", "结论：答案"},
		{"inline after close bracket", "叙述（见上）结论：答案", "叙述（见上）", "结论：答案"},
		{"no marker no conclusion", "只有过程\n没有结论", "", "只有过程\n没有结论"},
		{"table row is not a conclusion", "| 结论：x | 是表格 |\n数据", "", "| 结论：x | 是表格 |\n数据"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, a := SplitAtConclusion(c.in)
			if p != c.wantProcess || a != c.wantAnswer {
				t.Fatalf("got (%q, %q), want (%q, %q)", p, a, c.wantProcess, c.wantAnswer)
			}
		})
	}
}

func TestSplitParagraphs(t *testing.T) {
	got := SplitParagraphs("A\n\nB\n\n\nC\n")
	if len(got) != 3 || got[0] != "A" || got[1] != "B" || got[2] != "C" {
		t.Fatalf("got %q", got)
	}
}

func TestSplitProcessAnswer_FoundFlag(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantFound bool
	}{
		{"explicit marker", "过程\n<--- 结论 --->\n答案", true},
		{"missing bracket marker", "过程\n<--- 结论 ---\n答案", true},
		{"glued marker", "过程<--- 结论 --->答案", true},
		{"fallback conclusion line", "过程\n结论：答案", true},
		{"fallback bold colon inside", "过程\n**结论：** 答案", true},
		{"fallback heading", "过程\n### 结论\n答案", true},
		{"inline conclusion", "过程。结论：答案", true},
		{"inline after colon", "叙述：结论：答案", true},
		{"conclusion is first line", "结论：答案", true},
		{"no separator", "只有一段文字\n没有标记", false},
		{"marker at end carries no answer", "过程\n<--- 结论 --->", false},
		{"missing bracket marker at end", "过程\n<--- 结论 ---", false},
		{"marker in inline code ignored", "说明 `<--- 结论 --->`\n答案", false},
		{"real marker after inline mention", "说明 `<--- 结论 --->`\n<--- 结论 --->\n答案", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, found := SplitProcessAnswer(c.in); found != c.wantFound {
				t.Fatalf("found = %v, want %v", found, c.wantFound)
			}
		})
	}
}

func TestBoldFirstLine(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain sentence", "门店导出消息约 1/3 未被消费。\n\n依据：...", "**门店导出消息约 1/3 未被消费。**\n\n依据：..."},
		{"already bold", "**结论**：答案", "**结论**：答案"},
		{"heading", "## 结论\n答案", "## 结论\n答案"},
		{"list", "- 第一项\n- 第二项", "- 第一项\n- 第二项"},
		{"leading blank lines", "\n\n结论：答案\n依据", "\n\n**结论：答案**\n依据"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := BoldFirstLine(c.in); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestBoldFirstLineSkipsOrderedListsAndIndentedBlocks(t *testing.T) {
	cases := []string{
		"1. 第一项\n2. 第二项",
		"    indented code",
		"+ plus item",
		"---",
		"结论：**X** 已确认",
	}
	for _, in := range cases {
		if got := BoldFirstLine(in); got != in {
			t.Fatalf("BoldFirstLine(%q) = %q, want unchanged", in, got)
		}
	}
	if got := BoldFirstLine("结论：答案  \n依据"); got != "**结论：答案**  \n依据" {
		t.Fatalf("hard break = %q", got)
	}
}

func TestEmphasizeConclusionLabel(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare label with colon", "结论：答案\n依据", "**结论**：答案\n依据"},
		{"halfwidth colon", "结论: 答案", "**结论**: 答案"},
		{"space before colon", "结论 ：答案", "**结论** ：答案"},
		{"label alone", "结论\n门店消息未消费", "**结论**\n门店消息未消费"},
		{"already bold", "**结论**：答案", "**结论**：答案"},
		{"bold with colon", "**结论：** 答案", "**结论：** 答案"},
		{"preamble label", "初步结论：X", "初步结论：X"},
		{"table row", "| 结论：x | y |", "| 结论：x | y |"},
		{"list item", "- 结论：x", "- 结论：x"},
		{"quoted line", "> 结论：x", "> 结论：x"},
		{"indented line", "  结论：x", "  结论：x"},
		{"prose mention", "这就得出结论：x", "这就得出结论：x"},
		{"fenced code", "```\n结论：x\n```", "```\n结论：x\n```"},
		{"label on later line", "背景\n\n结论：答案", "背景\n\n**结论**：答案"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EmphasizeConclusionLabel(c.in); got != c.want {
				t.Fatalf("EmphasizeConclusionLabel(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestExtractPreamble(t *testing.T) {
	complete := PreambleStartMarker + "\n🔍 排查初判 · 待验证\n初步结论：优先怀疑投递链路。\n" +
		PreambleEndMarker + "\n先查日志确认投递。\n\n" + ConclusionMarker + "\n答案"
	quoted := "> " + PreambleStartMarker + "\n> 初步结论：带引用。\n> " + PreambleEndMarker + "\n答案"

	cases := []struct {
		name         string
		in           string
		wantPreamble string
		wantRest     string
	}{
		{"complete", complete, "🔍 排查初判 · 待验证\n初步结论：优先怀疑投递链路。", "先查日志确认投递。\n\n" + ConclusionMarker + "\n答案"},
		{"quoted markers", quoted, "> 初步结论：带引用。", "答案"},
		{"glued start", "先加载知识库。" + PreambleStartMarker + "\n初步结论：X\n" + PreambleEndMarker + "\n答案", "初步结论：X", "先加载知识库。\n答案"},
		{"glued end", PreambleStartMarker + "\n初步结论：X" + PreambleEndMarker + "答案", "初步结论：X", "答案"},
		{"glued both", "前文" + PreambleStartMarker + "初步结论：X" + PreambleEndMarker + "答案", "初步结论：X", "前文\n答案"},
		{"missing end bracket", PreambleStartMarker + "\n初步结论：X\n<--- 初判结束 ---\n答案", "初步结论：X", "答案"},
		{"missing both end brackets", PreambleStartMarker + "\n初步结论：X\n--- 初判结束 ---\n答案", "初步结论：X", "答案"},
		{"missing start bracket", "--- 初判 --->\n初步结论：X\n" + PreambleEndMarker + "\n答案", "初步结论：X", "答案"},
		{"missing all brackets", "--- 初判 ---\n初步结论：X\n--- 初判结束 ---\n答案", "初步结论：X", "答案"},
		{"missing end degrades", PreambleStartMarker + "\n初步结论：X\n\n先查日志。", "", PreambleStartMarker + "\n初步结论：X\n\n先查日志。"},
		{"inline code start ignored", "说明 `" + PreambleStartMarker + "`\n初步结论：X\n" + PreambleEndMarker + "\n答案", "", "说明 `" + PreambleStartMarker + "`\n初步结论：X\n" + PreambleEndMarker + "\n答案"},
		{"fenced markers ignored", "```\n" + PreambleStartMarker + "\n" + PreambleEndMarker + "\n```\n答案", "", "```\n" + PreambleStartMarker + "\n" + PreambleEndMarker + "\n```\n答案"},
		{"no markers", "只有过程", "", "只有过程"},
		{"empty block", PreambleStartMarker + "\n" + PreambleEndMarker + "\n答案", "", "答案"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, rest := ExtractPreamble(c.in)
			if p != c.wantPreamble || rest != c.wantRest {
				t.Fatalf("got (%q, %q), want (%q, %q)", p, rest, c.wantPreamble, c.wantRest)
			}
		})
	}
}

func TestExtractPreambleLive(t *testing.T) {
	incomplete := PreambleStartMarker + "\n初步结论：还在写"
	p, rest := ExtractPreambleLive(incomplete)
	if p != "初步结论：还在写" || strings.TrimSpace(rest) != "" {
		t.Fatalf("incomplete block: got (%q, %q)", p, rest)
	}

	complete := PreambleStartMarker + "\n初步结论：X\n" + PreambleEndMarker + "\n先查日志。"
	p, rest = ExtractPreambleLive(complete)
	if p != "初步结论：X" || !strings.Contains(rest, "先查日志") {
		t.Fatalf("complete block: got (%q, %q)", p, rest)
	}

	glued := "先加载知识库。" + PreambleStartMarker + "\n初步结论：还在写"
	p, rest = ExtractPreambleLive(glued)
	if p != "初步结论：还在写" || strings.TrimSpace(rest) != "先加载知识库。" {
		t.Fatalf("glued live block: got (%q, %q)", p, rest)
	}

	missingBracket := PreambleStartMarker + "\n初步结论：X\n<--- 初判结束 ---\n先查日志。"
	p, rest = ExtractPreambleLive(missingBracket)
	if p != "初步结论：X" || !strings.Contains(rest, "先查日志") {
		t.Fatalf("missing end bracket: got (%q, %q)", p, rest)
	}

	p, rest = ExtractPreambleLive("没有标记")
	if p != "" || rest != "没有标记" {
		t.Fatalf("no markers: got (%q, %q)", p, rest)
	}
}

func TestPreambleComplete(t *testing.T) {
	if !PreambleComplete(PreambleStartMarker + "\n初步结论：X\n" + PreambleEndMarker) {
		t.Fatal("complete block not detected")
	}
	if PreambleComplete(PreambleStartMarker + "\n初步结论：X") {
		t.Fatal("half block reported complete")
	}
	if !PreambleComplete(PreambleStartMarker + "\n初步结论：X\n<--- 初判结束 ---") {
		t.Fatal("missing end bracket should still count as complete")
	}
	if PreambleComplete("没有标记") {
		t.Fatal("plain text reported complete")
	}
}
