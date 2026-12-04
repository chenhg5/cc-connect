package core

import (
	"strings"
	"testing"
)

// TestCardBodyPipelineMorningFixes locks the 2026-12-04 card display fixes as
// one pipeline: preamble extraction -> conclusion split -> token stripping ->
// first-line bolding. The body must start at the conclusion; progress
// narration and marker mentions inside code must never leak into the body.
func TestCardBodyPipelineMorningFixes(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		wantBody    string // body prefix after the full pipeline
		wantProcess string // process substring; "" means no split expected
	}{
		{
			name:        "narration before bold conclusion spanning the sentence",
			in:          "先查知识库。\n已定位告警。\n**结论：发布预热噪声，无用户影响。**\n\n依据：...",
			wantBody:    "**结论：发布预热噪声，无用户影响。**",
			wantProcess: "先查知识库。",
		},
		{
			name:        "inline code marker mention ignored while a real label splits",
			in:          "说明 `" + ConclusionMarker + "` 的用法。\n过程\n结论：真正的答案",
			wantBody:    "**结论**：真正的答案",
			wantProcess: "说明",
		},
		{
			name:        "only an inline code marker mention does not split",
			in:          "说明 `" + ConclusionMarker + "` 只是文档\n关键信息都在这段",
			wantBody:    "**说明",
			wantProcess: "",
		},
		{
			name:        "fenced code marker mention does not split",
			in:          "```\n" + ConclusionMarker + "\n```\n代码示例",
			wantBody:    "```",
			wantProcess: "",
		},
		{
			name:        "preamble and conclusion together",
			in:          PreambleStartMarker + "\n初步结论：先查日志。\n" + PreambleEndMarker + "\n过程\n" + ConclusionMarker + "\n答案",
			wantBody:    "**答案**",
			wantProcess: "过程",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			preamble, rest := ExtractPreamble(c.in)
			process, answer, found := SplitProcessAnswer(rest)
			if c.wantProcess == "" {
				if found {
					t.Fatalf("unexpected split; process=%q answer=%q", process, answer)
				}
			} else if !found {
				t.Fatalf("expected a split")
			}
			display := stripProcessTokens(answer)
			body := BoldFirstLine(EmphasizeConclusionLabel(display))
			if !strings.HasPrefix(strings.TrimSpace(body), c.wantBody) {
				t.Fatalf("body = %q, want prefix %q", body, c.wantBody)
			}
			if c.wantProcess != "" {
				if p := stripProcessTokens(process); !strings.Contains(p, c.wantProcess) {
					t.Fatalf("process = %q, want substring %q", p, c.wantProcess)
				}
			}
			if c.name == "preamble and conclusion together" && !strings.Contains(preamble, "初步结论") {
				t.Fatalf("preamble = %q, want the 初判 block", preamble)
			}
		})
	}
}

// TestFenceEdgeCasesDoNotSwallowMarkers guards the fence state machine: a
// one-line fence must not open a block that swallows the rest of the reply,
// and a marker inside a real fenced block must still be ignored.
func TestFenceEdgeCasesDoNotSwallowMarkers(t *testing.T) {
	in := "```go test ./...```\n过程\n" + ConclusionMarker + "\n答案"
	process, answer, found := SplitProcessAnswer(in)
	if !found {
		t.Fatalf("one-line fence swallowed the real marker")
	}
	if !strings.Contains(process, "```go test ./...```") || answer != "答案" {
		t.Fatalf("process=%q answer=%q", process, answer)
	}
	if _, _, found := SplitProcessAnswer("~~~\n" + ConclusionMarker + "\n~~~\n答案"); found {
		t.Fatalf("marker inside a ~~~ fence must not split")
	}
	if _, _, found := SplitProcessAnswer("```\n" + ConclusionMarker + "\n答案"); found {
		t.Fatalf("marker after an unterminated fence is fence content")
	}
}

func TestSplitAtToolBoundary(t *testing.T) {
	parts := []string{"先查知识库。", "\n", "结论：答案"}
	if p, a := SplitAtToolBoundary(parts, 2); p != "先查知识库。\n" || a != "结论：答案" {
		t.Fatalf("got (%q, %q)", p, a)
	}
	for _, boundary := range []int{-1, 0, len(parts)} {
		if p, a := SplitAtToolBoundary(parts, boundary); p != "" || a != "" {
			t.Fatalf("boundary %d: got (%q, %q), want empty", boundary, p, a)
		}
	}
}

func TestStripProcessTokensRemovesTokensInsideFences(t *testing.T) {
	in := "```\nKNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-x\n```\n可见"
	got := stripProcessTokens(in)
	if strings.Contains(got, "KNOWLEDGE_CACHE_DIR") {
		t.Fatalf("token leaked from a fenced block: %q", got)
	}
	if !strings.Contains(got, "```") || !strings.Contains(got, "可见") {
		t.Fatalf("fence or visible text lost: %q", got)
	}
}

// TestStripProcessTokensKeepsMarkerMentionsInCode guards the companion fix:
// prose that quotes a marker inside a code span or fenced block must stay
// readable, while real protocol markers are still removed.
func TestStripProcessTokensKeepsMarkerMentionsInCode(t *testing.T) {
	inline := "说明 `" + ConclusionMarker + "` 用法"
	if got := stripProcessTokens(inline); got != inline {
		t.Fatalf("inline mention = %q, want %q", got, inline)
	}
	fenced := "```\n" + PreambleStartMarker + "\n" + ConclusionMarker + "\n```"
	if got := stripProcessTokens(fenced); got != fenced {
		t.Fatalf("fenced mention = %q, want %q", got, fenced)
	}
	if got := stripProcessTokens("前文" + ConclusionMarker + "后文"); got != "前文后文" {
		t.Fatalf("real marker = %q, want %q", got, "前文后文")
	}
}
