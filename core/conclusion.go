package core

import (
	"regexp"
	"strings"
)

// ConclusionMarker is the explicit, machine-read separator the agent prints on
// its own line right before the final answer. Code splits on it to fold the
// process above into a panel; the marker line itself is never shown.
const ConclusionMarker = "<--- 结论 --->"

// conclusionMarkerRe tolerates a missing leading "<" or trailing ">", matching
// the 初判 marker handling: one dropped character should not cost the split.
var conclusionMarkerRe = regexp.MustCompile(`<?--- 结论 --->?`)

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
// findConclusionMarker locates the first real conclusion marker anywhere in
// the text, tolerating a missing leading "<" or trailing ">". A marker that is
// merely mentioned inside inline code or a fenced code block is ignored: the
// model often documents the marker itself, and treating that mention as a
// separator folds the actual answer into the process panel.
func findConclusionMarker(lines []string) (line, start, end int) {
	fenced := fencedLines(lines)
	for i, l := range lines {
		if fenced[i] {
			continue
		}
		for _, loc := range conclusionMarkerRe.FindAllStringIndex(l, -1) {
			if inInlineCode(l, loc[0]) {
				continue
			}
			return i, loc[0], loc[1]
		}
	}
	return -1, -1, -1
}

// fenceDelimiter reports whether line starts a code fence and returns the
// delimiter plus the remainder after it. A one-line fence such as
// "```go test ./...```" is a complete code line, not a block opener.
func fenceDelimiter(line string) (delim, rest string, ok bool) {
	t := strings.TrimSpace(line)
	for _, d := range []string{"```", "~~~"} {
		if strings.HasPrefix(t, d) {
			return d, strings.TrimSpace(t[len(d):]), true
		}
	}
	return "", "", false
}

// updateFence returns the fence state after a delimiter line. A line that both
// opens and closes on the same line does not change the state; inside a block
// only a bare delimiter closes it.
func updateFence(inFence bool, delim, rest string) bool {
	if inFence {
		return rest != ""
	}
	return !strings.HasSuffix(rest, delim)
}

// fencedLines marks the lines that belong to a fenced code block, including
// the fence delimiter lines themselves.
func fencedLines(lines []string) []bool {
	out := make([]bool, len(lines))
	inFence := false
	for i, l := range lines {
		delim, rest, ok := fenceDelimiter(l)
		if ok {
			out[i] = true
			inFence = updateFence(inFence, delim, rest)
			continue
		}
		out[i] = inFence
	}
	return out
}

// inInlineCode reports whether pos on line falls inside a `code span`.
func inInlineCode(line string, pos int) bool {
	if pos > len(line) {
		pos = len(line)
	}
	return strings.Count(line[:pos], "`")%2 == 1
}

// isConclusionMarkerLine reports whether the line consists only of the
// conclusion marker, allowing blockquote/bold decoration and a missing angle
// bracket. Used to keep the marker out of the running body.
func isConclusionMarkerLine(line string) bool {
	loc := conclusionMarkerRe.FindStringIndex(line)
	if loc == nil {
		return false
	}
	before := strings.Trim(line[:loc[0]], "*_ \t>")
	after := strings.Trim(line[loc[1]:], "*_ \t")
	return before == "" && after == ""
}

func SplitProcessAnswer(md string) (process, answer string, found bool) {
	lines := strings.Split(md, "\n")
	if li, start, end := findConclusionMarker(lines); li >= 0 {
		before := strings.TrimRight(strings.Join(lines[:li], "\n"), "\n")
		if frag := keepMarkerFragment(lines[li][:start]); frag != "" {
			if before != "" {
				before += "\n"
			}
			before += frag
		}
		afterFrag := keepMarkerFragment(lines[li][end:])
		after := afterFrag
		if rest := strings.Join(lines[li+1:], "\n"); rest != "" {
			if after != "" {
				after += "\n"
			}
			after += rest
		}
		if strings.TrimSpace(after) != "" {
			return before, strings.TrimLeft(after, "\n"), true
		}
		// marker at the very end carries no answer: fall through to the
		// top-level 结论： fallback.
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
	// Last resort: the model sometimes writes "…。结论：…" inside one
	// paragraph instead of putting 结论： on its own line. Split at the last
	// occurrence that follows a sentence boundary, so the conclusion can be
	// quoted apart from the evidence blob.
	if pos := findInlineConclusion(md); pos >= 0 {
		process := strings.TrimRight(strings.TrimSpace(md[:pos]), "\n")
		answer := strings.TrimSpace(md[pos:])
		if answer != "" {
			return process, answer, true
		}
	}
	return "", md, false
}

// findInlineConclusion returns the last in-line 结论： marker that follows a
// sentence or clause boundary (start, newline, sentence punctuation, or a
// colon/close bracket), or -1. The boundary check keeps prose such as
// "这就可以得出结论：…" from being mistaken for the answer, and markers
// mentioned inside inline code or fenced code are ignored.
func findInlineConclusion(md string) int {
	best := -1
	markers := []string{"**结论：**", "**结论:**", "**结论**：", "**结论**:", "结论：", "结论:"}
	lines := strings.Split(md, "\n")
	fenced := fencedLines(lines)
	offset := 0
	for li, line := range lines {
		if !fenced[li] {
			for _, marker := range markers {
				off := 0
				for {
					i := strings.Index(line[off:], marker)
					if i < 0 {
						break
					}
					pos := off + i
					if inInlineCode(line, pos) {
						off = pos + len(marker)
						continue
					}
					// Keep a bold opener with the conclusion: for
					// "…。**结论：答案**" the split must land before "**",
					// otherwise the process keeps a dangling "**" and the
					// answer loses its opening bold run.
					answerPos := pos
					for answerPos >= 2 && line[answerPos-1] == '*' && line[answerPos-2] == '*' {
						answerPos -= 2
					}
					abs := offset + answerPos
					if strings.TrimSpace(md[offset+pos+len(marker):]) != "" &&
						endsWithConclusionBoundary(md[:abs]) && abs > best {
						best = abs
					}
					off = pos + len(marker)
				}
			}
		}
		offset += len(line) + 1
	}
	return best
}

// SplitAtToolBoundary splits accumulated assistant text chunks at the index
// that started after the last tool event (tool_use or tool_result, whichever
// the adapter emits). Everything before the boundary is process narration;
// everything after it is the final answer. It returns ("", "") when either
// side would be empty.
func SplitAtToolBoundary(parts []string, boundary int) (process, answer string) {
	if boundary <= 0 || boundary >= len(parts) {
		return "", ""
	}
	process = strings.Join(parts[:boundary], "")
	answer = strings.Join(parts[boundary:], "")
	if strings.TrimSpace(process) == "" || strings.TrimSpace(answer) == "" {
		return "", ""
	}
	return process, answer
}

func endsWithConclusionBoundary(s string) bool {
	s = strings.TrimRight(s, " \t")
	if s == "" {
		return true
	}
	for _, p := range []string{"\n", "。", "；", "！", "？", ".", ";", "!", "?",
		"：", ":", "）", ")", "】", "」", "》", "*"} {
		if strings.HasSuffix(s, p) {
			return true
		}
	}
	return false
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
	t = strings.TrimLeft(t, ">")
	t = strings.TrimSpace(t)
	return strings.Trim(t, "*_ ")
}

// preambleStartRe/preambleEndRe match the markers with optional angle
// brackets: models occasionally drop the leading "<" or the trailing ">", and
// a single missing character used to swallow the whole block into the body.
// The start pattern requires " ---" right after 初判, so it never matches the
// closing marker.
var (
	preambleStartRe = regexp.MustCompile(`<?--- 初判 --->?`)
	preambleEndRe   = regexp.MustCompile(`<?--- 初判结束 --->?`)
)

// findPreambleStart locates the first start marker anywhere in the text.
// Matching is substring-based rather than line-based: cc-connect joins
// assistant messages without inserting a separator, so a compliant marker can
// end up glued to the tail of the preceding paragraph ("…记录。<--- 初判 --->").
// It returns the matched marker's start and end offsets.
func findPreambleStart(lines []string) (line, start, end int) {
	fenced := fencedLines(lines)
	for i, l := range lines {
		if fenced[i] {
			continue
		}
		for _, loc := range preambleStartRe.FindAllStringIndex(l, -1) {
			if inInlineCode(l, loc[0]) {
				continue
			}
			return i, loc[0], loc[1]
		}
	}
	return -1, -1, -1
}

// findPreambleEnd locates the closing marker at or after the start marker.
// from is the offset on startLine to begin searching (past the start marker).
// Markers inside inline code or fenced code are mentions, not real markers.
func findPreambleEnd(lines []string, startLine, from int) (line, start, end int) {
	fenced := fencedLines(lines)
	for i := startLine; i < len(lines); i++ {
		if fenced[i] {
			continue
		}
		off := 0
		if i == startLine {
			off = from
			if off > len(lines[i]) {
				off = len(lines[i])
			}
		}
		for _, loc := range preambleEndRe.FindAllStringIndex(lines[i][off:], -1) {
			pos := off + loc[0]
			if inInlineCode(lines[i], pos) {
				continue
			}
			return i, pos, off + loc[1]
		}
	}
	return -1, -1, -1
}

// keepMarkerFragment returns the prose that shared a line with a marker,
// dropping markdown decoration that only wrapped the marker ("> ", "**").
func keepMarkerFragment(frag string) string {
	if normalizeMarkerLine(frag) == "" {
		return ""
	}
	return strings.TrimSpace(frag)
}

// extractPreambleBlock pulls the text between the two markers and rebuilds the
// rest without them, preserving prose glued to either marker.
func extractPreambleBlock(lines []string, startLine, startStart, startEnd, endLine, endStart, endEnd int) (preamble, rest string) {
	if startLine == endLine {
		preamble = strings.TrimSpace(lines[startLine][startEnd:endStart])
	} else {
		parts := make([]string, 0, endLine-startLine+1)
		parts = append(parts, keepMarkerFragment(lines[startLine][startEnd:]))
		parts = append(parts, lines[startLine+1:endLine]...)
		parts = append(parts, keepMarkerFragment(lines[endLine][:endStart]))
		preamble = strings.TrimSpace(strings.Join(parts, "\n"))
	}
	kept := make([]string, 0, len(lines))
	kept = append(kept, lines[:startLine]...)
	if frag := keepMarkerFragment(lines[startLine][:startStart]); frag != "" {
		kept = append(kept, frag)
	}
	if frag := keepMarkerFragment(lines[endLine][endEnd:]); frag != "" {
		kept = append(kept, frag)
	}
	kept = append(kept, lines[endLine+1:]...)
	return preamble, strings.Join(kept, "\n")
}

// PreambleComplete reports whether md contains both preamble markers.
func PreambleComplete(md string) bool {
	lines := strings.Split(md, "\n")
	startLine, _, startEnd := findPreambleStart(lines)
	if startLine < 0 {
		return false
	}
	endLine, _, _ := findPreambleEnd(lines, startLine, startEnd)
	return endLine >= 0
}

// ExtractPreamble pulls a complete preamble block out of md. Complete means
// both markers are present; otherwise the preamble is empty and md is
// returned unchanged (the block then folds into the process panel as before).
func ExtractPreamble(md string) (preamble, rest string) {
	lines := strings.Split(md, "\n")
	startLine, startStart, startEnd := findPreambleStart(lines)
	if startLine < 0 {
		return "", md
	}
	endLine, endStart, endEnd := findPreambleEnd(lines, startLine, startEnd)
	if endLine < 0 || (endLine == startLine && endStart == startEnd) {
		return "", md
	}
	return extractPreambleBlock(lines, startLine, startStart, startEnd, endLine, endStart, endEnd)
}

// ExtractPreambleLive is the streaming variant: a half-written block (closing
// marker not arrived yet) is also returned so the pinned area can render while
// the model is still typing. The block is removed from rest in both cases to
// avoid duplicating it in the folded process panel.
func ExtractPreambleLive(md string) (preamble, rest string) {
	lines := strings.Split(md, "\n")
	startLine, startStart, startEnd := findPreambleStart(lines)
	if startLine < 0 {
		return "", md
	}
	endLine, endStart, endEnd := findPreambleEnd(lines, startLine, startEnd)
	if endLine >= 0 {
		return extractPreambleBlock(lines, startLine, startStart, startEnd, endLine, endStart, endEnd)
	}
	parts := make([]string, 0, len(lines)-startLine)
	parts = append(parts, lines[startLine][startEnd:])
	parts = append(parts, lines[startLine+1:]...)
	preamble = truncateIf(strings.TrimSpace(strings.Join(parts, "\n")), preambleLiveMaxChars)
	kept := append([]string{}, lines[:startLine]...)
	if frag := keepMarkerFragment(lines[startLine][:startStart]); frag != "" {
		kept = append(kept, frag)
	}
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

// conclusionLabelRes match a line-start conclusion label. The colon may sit
// outside the bold run (**结论**：) or inside it (**结论：**), with optional
// spaces around it; the heading form (#/##/### 结论) is matched separately.
var conclusionLabelRes = []*regexp.Regexp{
	regexp.MustCompile(`^\*\*结论\s*[:：]\s*\*\*`), // **结论：** / **结论 : **
	regexp.MustCompile(`^\*\*结论\*\*\s*[:：]`),    // **结论**： / **结论** :
	regexp.MustCompile(`^\*\*结论\s*[:：]`),        // **结论：整句加粗**（bold run spans the whole sentence）
	regexp.MustCompile(`^结论\s*[:：]`),            // 结论： / 结论 :
}

// conclusionHeadingRe matches a markdown heading that names the conclusion
// section: # 结论 / ## **结论**： / ### 结论与建议.
var conclusionHeadingRe = regexp.MustCompile(`^#{1,6}\s*(?:\*\*)?结论`)

func isConclusionLine(t string) bool {
	for _, re := range conclusionLabelRes {
		if re.MatchString(t) {
			return true
		}
	}
	return conclusionHeadingRe.MatchString(t)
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

// EmphasizeConclusionLabel bolds just the "结论" word when it starts a line as
// the conclusion label, so the label stands out without bolding the whole
// sentence. Lines that are indented, quoted, list items, table rows, fenced
// code or already bold are left untouched; "初步结论" (the 初判 section label)
// never matches.
// conclusionEmphasisRe matches a bare conclusion label at the start of a
// flush-left line: 结论 alone or 结论 followed by an optional space and a
// colon. Already-bold, heading, list, quote and table forms never reach it.
var conclusionEmphasisRe = regexp.MustCompile(`^(结论)(\s*[：:].*)?$`)

func EmphasizeConclusionLabel(s string) string {
	lines := strings.Split(s, "\n")
	inFence := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			inFence = !inFence
			continue
		}
		if inFence || line != t {
			continue
		}
		if strings.HasPrefix(t, "|") || strings.HasPrefix(t, "**") {
			continue
		}
		if loc := conclusionEmphasisRe.FindStringSubmatch(t); loc != nil {
			// loc[2] keeps the colon (and any spacing before it) plus the rest
			// of the line, so only the two label characters become bold.
			lines[i] = "**" + loc[1] + "**" + loc[2]
		}
	}
	return strings.Join(lines, "\n")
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
