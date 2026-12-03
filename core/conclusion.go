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
	process, answer, _ = SplitProcessAnswer(md)
	return process, answer
}

// SplitProcessAnswer is SplitAtConclusion plus whether an explicit separator
// (marker or top-level conclusion line) was found. Callers that fold the
// process into a panel need the flag: without a separator the whole reply is
// the answer, so there is no process to fold.
func SplitProcessAnswer(md string) (process, answer string, found bool) {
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
		return before, strings.TrimLeft(after, "\n"), true
	}
	for i, line := range lines {
		if !isConclusionLine(strings.TrimSpace(line)) {
			continue
		}
		if i == 0 {
			return "", md, true
		}
		return strings.TrimRight(strings.Join(lines[:i], "\n"), "\n"), strings.Join(lines[i:], "\n"), true
	}
	return "", md, false
}

func isConclusionMarkerLine(line string) bool {
	return normalizeMarkerLine(line) == ConclusionMarker
}

// Preamble markers pin the opening assessment block (the 初判) outside the
// folded process panel. Both markers must be present: a half-written block
// (streaming, or the model forgot the closing marker) degrades to the normal
// folding behaviour so no text is lost.
const (
	PreambleStartMarker = "<--- 初判 --->"
	PreambleEndMarker   = "<--- 初判结束 --->"
	// preambleLiveMaxChars bounds a half-written block while streaming. The
	// normal 初判 is far below this; the guard only stops a model that forgot
	// the closing marker from pinning an unbounded blob into the card.
	preambleLiveMaxChars = 4000
)

// normalizeMarkerLine trims the decoration markdown renderers may wrap around
// a marker line (blockquote prefix, bold/italic wrappers).
func normalizeMarkerLine(line string) string {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "> ")
	return strings.Trim(t, "*_ ")
}

// ExtractPreamble pulls a complete preamble block out of md. Complete means
// both markers are present; otherwise the preamble is empty and md is
// returned unchanged (the block then folds into the process panel as before).
func ExtractPreamble(md string) (preamble, rest string) {
	lines := strings.Split(md, "\n")
	start := -1
	end := -1
	for i, line := range lines {
		t := normalizeMarkerLine(line)
		if start < 0 {
			if t == PreambleStartMarker {
				start = i
			}
			continue
		}
		if t == PreambleEndMarker {
			end = i
			break
		}
	}
	if start < 0 || end <= start {
		return "", md
	}
	preamble = strings.TrimSpace(strings.Join(lines[start+1:end], "\n"))
	kept := make([]string, 0, len(lines)-(end-start+1))
	kept = append(kept, lines[:start]...)
	kept = append(kept, lines[end+1:]...)
	return preamble, strings.Join(kept, "\n")
}

// ExtractPreambleLive is the streaming variant: a half-written block (closing
// marker not arrived yet) is also returned so the pinned area can render while
// the model is still typing. The block is removed from rest in both cases to
// avoid duplicating it in the folded process panel.
func ExtractPreambleLive(md string) (preamble, rest string) {
	lines := strings.Split(md, "\n")
	start := -1
	for i, line := range lines {
		if normalizeMarkerLine(line) == PreambleStartMarker {
			start = i
			break
		}
	}
	if start < 0 {
		return "", md
	}
	end := -1
	for i := start + 1; i < len(lines); i++ {
		if normalizeMarkerLine(lines[i]) == PreambleEndMarker {
			end = i
			break
		}
	}
	if end < 0 {
		preamble = truncateIf(strings.TrimSpace(strings.Join(lines[start+1:], "\n")), preambleLiveMaxChars)
		kept := append([]string{}, lines[:start]...)
		return preamble, strings.Join(kept, "\n")
	}
	preamble = strings.TrimSpace(strings.Join(lines[start+1:end], "\n"))
	kept := make([]string, 0, len(lines)-(end-start+1))
	kept = append(kept, lines[:start]...)
	kept = append(kept, lines[end+1:]...)
	return preamble, strings.Join(kept, "\n")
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

// QuoteFirstParagraph renders the first prose paragraph as a blockquote, so
// the conclusion stands apart from the evidence that follows. Non-prose first
// blocks (headings, lists, tables, code, quotes) are left untouched.
func QuoteFirstParagraph(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	idx := strings.Index(s, "\n\n")
	first, rest := s, ""
	if idx >= 0 {
		first, rest = s[:idx], s[idx:]
	}
	trimmed := strings.TrimSpace(first)
	if trimmed == "" {
		return s
	}
	switch {
	case strings.HasPrefix(trimmed, ">"),
		strings.HasPrefix(trimmed, "#"),
		strings.HasPrefix(trimmed, "|"),
		strings.HasPrefix(trimmed, "- "),
		strings.HasPrefix(trimmed, "* "),
		strings.HasPrefix(trimmed, "+ "),
		strings.HasPrefix(trimmed, "```"),
		strings.HasPrefix(trimmed, "---"):
		return s
	}
	if isOrderedListLine(trimmed) {
		return s
	}
	lines := strings.Split(first, "\n")
	for i, line := range lines {
		lines[i] = "> " + line
	}
	return strings.Join(lines, "\n") + rest
}

// BoldFirstLine makes the first non-empty line bold so the conclusion reads as
// the body's lead. Lines that are already bold, headings, lists, tables, quotes
// or code fences are left untouched.
func BoldFirstLine(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.TrimLeft(line, " \t") != line {
			return s // leading indentation (code/quote): leave it alone
		}
		switch {
		case strings.HasPrefix(t, "**"),
			strings.HasPrefix(t, "#"),
			strings.HasPrefix(t, "|"),
			strings.HasPrefix(t, "- "),
			strings.HasPrefix(t, "* "),
			strings.HasPrefix(t, "+ "),
			strings.HasPrefix(t, ">"),
			strings.HasPrefix(t, "```"),
			strings.HasPrefix(t, "---"):
			return s
		}
		if isOrderedListLine(t) || strings.Contains(t, "**") {
			return s
		}
		trimmed := strings.TrimRight(line, " \t")
		suffix := line[len(trimmed):]
		lines[i] = "**" + strings.TrimSpace(trimmed) + "**" + suffix
		return strings.Join(lines, "\n")
	}
	return s
}

// isOrderedListLine reports whether the line starts with "1. " / "1) " / "1、".
func isOrderedListLine(t string) bool {
	i := 0
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(t) {
		return false
	}
	rest := t[i:]
	return strings.HasPrefix(rest, ". ") || strings.HasPrefix(rest, ".\t") ||
		strings.HasPrefix(rest, ") ") || strings.HasPrefix(rest, ")\t") ||
		strings.HasPrefix(rest, "、 ") || strings.HasPrefix(rest, "、\t")
}
