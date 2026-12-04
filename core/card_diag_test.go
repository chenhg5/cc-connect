package core

import "testing"

func TestSplitProcessAnswerSource(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		wantSrc     splitSource
		wantLabel   string
		wantBounded string
	}{
		{"marker exact", "过程\n<--- 结论 --->\n答案", splitSourceMarker, "exact", ""},
		{"marker fuzzy", "过程\n--- 结论 ---\n答案", splitSourceMarker, "fuzzy", ""},
		{"line label", "过程\n**结论：** 答案", splitSourceLine, "**结论：** 答案", ""},
		{"inline", "叙述：结论：答案", splitSourceInline, "结论：", "："},
		{"none", "只有过程", splitSourceNone, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, found, src, label, boundary := splitProcessAnswer(c.in)
			if src != c.wantSrc {
				t.Fatalf("source = %q, want %q", src, c.wantSrc)
			}
			if label != c.wantLabel {
				t.Fatalf("label = %q, want %q", label, c.wantLabel)
			}
			if boundary != c.wantBounded {
				t.Fatalf("boundary = %q, want %q", boundary, c.wantBounded)
			}
			if (src != splitSourceNone) != found {
				t.Fatalf("found = %v inconsistent with source %q", found, src)
			}
		})
	}
}

func TestAnalyzePreamble(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want PreambleInfo
	}{
		{
			"complete",
			"前文\n" + PreambleStartMarker + "\n初步结论：X\n" + PreambleEndMarker + "\n答案",
			PreambleInfo{StartCount: 1, EndCount: 1, Ordered: true},
		},
		{
			"start only",
			PreambleStartMarker + "\n初步结论：X",
			PreambleInfo{StartCount: 1, Ordered: false},
		},
		{
			"end only",
			"初步结论：X\n" + PreambleEndMarker,
			PreambleInfo{EndCount: 1, Ordered: false},
		},
		{
			"out of order",
			PreambleEndMarker + "\n" + PreambleStartMarker,
			PreambleInfo{StartCount: 1, EndCount: 1, Ordered: false},
		},
		{
			"glued both sides",
			"前文" + PreambleStartMarker + "\n初步结论：X\n" + PreambleEndMarker + "后文",
			PreambleInfo{StartCount: 1, EndCount: 1, Ordered: true, GluedBefore: true, GluedAfter: true},
		},
		{
			"quoted",
			"> " + PreambleStartMarker + "\n> 初步结论：X\n> " + PreambleEndMarker,
			PreambleInfo{StartCount: 1, EndCount: 1, Ordered: true, Quoted: true},
		},
		{
			"fenced",
			"```\n" + PreambleStartMarker + "\n```\n" + PreambleEndMarker,
			PreambleInfo{StartCount: 1, EndCount: 1, Ordered: true, Fenced: true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnalyzePreamble(c.in); got != c.want {
				t.Fatalf("AnalyzePreamble() = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestBoldFirstLineReason(t *testing.T) {
	cases := map[string]string{
		"结论：答案":     "applied",
		"**结论**：答案": "already_bold",
		"## 结论":     "heading",
		"| a |":     "table",
		"- a":       "list",
		"> a":       "quote",
		"```":       "fenced_code",
		"  缩进":      "indented",
		"":          "empty",
	}
	for in, want := range cases {
		if _, reason := boldFirstLine(in); reason != want {
			t.Fatalf("boldFirstLine(%q) reason = %q, want %q", in, reason, want)
		}
	}
}

func TestEmphasizeConclusionLabelCount(t *testing.T) {
	_, n := emphasizeConclusionLabel("结论：A\n\n结论：B")
	if n != 2 {
		t.Fatalf("emphasized = %d, want 2", n)
	}
	if _, n := emphasizeConclusionLabel("初步结论：A"); n != 0 {
		t.Fatalf("preamble label must not count, got %d", n)
	}
}

func TestStripProcessTokensCount(t *testing.T) {
	out, n := stripProcessTokensCount("前文\nKNOWLEDGE_CACHE_DIR=/tmp/x\n中间<--- 初判 --->后文")
	if n != 2 {
		t.Fatalf("removed = %d, want 2", n)
	}
	if out == "" || out != "前文\n中间后文" {
		t.Fatalf("out = %q, want 前文\\n中间后文", out)
	}
}

func TestDiagSnippetAndCut(t *testing.T) {
	s := "第一行\n\n  触发机制：X  \n结论：答案"
	if got := diagSnippet(s, []string{"结论："}, 20); got != "结论：答案" {
		t.Fatalf("snippet = %q", got)
	}
	if got := diagCut("一二三四五", 3); got != "一二三…" {
		t.Fatalf("cut = %q", got)
	}
	if got := diagSnippet(s, []string{"不存在"}, 20); got != "" {
		t.Fatalf("snippet = %q, want empty", got)
	}
}
