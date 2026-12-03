package core

import "testing"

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
		{"fallback to 结论 line", "过程 A\n过程 B\n结论：答案", "过程 A\n过程 B", "结论：答案"},
		{"fallback bold 结论", "过程\n**结论**：答案", "过程", "**结论**：答案"},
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
		{"fallback conclusion line", "过程\n结论：答案", true},
		{"conclusion is first line", "结论：答案", true},
		{"no separator", "只有一段文字\n没有标记", false},
		{"marker at end carries no answer", "过程\n<--- 结论 --->", false},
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

func TestQuoteFirstParagraph(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "结论：答案\n\n依据：...", "> 结论：答案\n\n依据：..."},
		{"already bold", "**结论**：答案\n\n依据", "> **结论**：答案\n\n依据"},
		{"heading", "## 结论\n\n依据", "## 结论\n\n依据"},
		{"list", "- 第一项\n- 第二项", "- 第一项\n- 第二项"},
		{"table", "| a | b |\n|---|---|", "| a | b |\n|---|---|"},
		{"ordered list", "1. 第一项\n2. 第二项", "1. 第一项\n2. 第二项"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := QuoteFirstParagraph(c.in); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
