package core

import "strings"

// ConclusionMarker is the explicit, machine-read separator the agent prints on
// its own line right before the final answer. Code splits on it to fold the
// process above into a panel; the marker line itself is never shown.
const ConclusionMarker = "<--- 结论 --->"

// SplitAtConclusion splits a reply into (process, answer).
//
// It prefers the explicit ConclusionMarker line, because matching on the word
// 结论 alone is fragile: "最终结论是"、"小结"、"这就得出结论" all read like
// conclusions but are not, and a stray "结论：" inside the narrative would cut
// the wrong place. Without a marker it falls back to a top-level "结论：" line
// so older output still folds; a reply with neither is returned unchanged.
func SplitAtConclusion(md string) (process, answer string) {
	lines := strings.Split(md, "\n")
	for i, line := range lines {
		if !isConclusionMarkerLine(line) {
			continue
		}
		before := strings.TrimRight(strings.Join(lines[:i], "\n"), "\n")
		after := strings.Join(lines[i+1:], "\n")
		if strings.TrimSpace(after) == "" {
			break // marker at the very end carries no answer: ignore it
		}
		return before, strings.TrimLeft(after, "\n")
	}
	return SplitConclusion(md)
}

func isConclusionMarkerLine(line string) bool {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "> ")
	t = strings.Trim(t, "*_ ")
	return t == ConclusionMarker
}

// SplitConclusion splits a reply at its first top-level conclusion line
// ("结论：" / "结论:" / "**结论**："). lead is everything before it (the process
// narrative), main is the conclusion and what follows. When the conclusion is
// already the first line, or absent, lead is empty and main is unchanged.
func SplitConclusion(md string) (lead, main string) {
	lines := strings.Split(md, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !isConclusionLine(t) {
			continue
		}
		if i == 0 {
			return "", md
		}
		return strings.TrimRight(strings.Join(lines[:i], "\n"), "\n"), strings.Join(lines[i:], "\n")
	}
	return "", md
}

func isConclusionLine(t string) bool {
	for _, prefix := range []string{"**结论**：", "**结论**:", "结论：", "结论:"} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

// SplitParagraphs splits text on blank lines into non-empty paragraphs, so a
// long process narrative can become one timeline line per paragraph.
func SplitParagraphs(text string) []string {
	var out []string
	for _, block := range strings.Split(text, "\n\n") {
		if p := strings.TrimSpace(block); p != "" {
			out = append(out, p)
		}
	}
	return out
}
