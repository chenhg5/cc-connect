package core

import (
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Slack mrkdwn regex patterns (compiled once).
var (
	reSlackCodeBlock  = regexp.MustCompile("(?s)```[^\\n`]*\\n?(.*?)```")
	reSlackInlineCode = regexp.MustCompile("`([^`]+)`")
	reSlackLink       = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	reSlackBareFile   = regexp.MustCompile(`<file://([^>\s]+)>`)
	reSlackBoldItalic = regexp.MustCompile(`\*\*\*(.+?)\*\*\*`)
	reSlackBold       = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reSlackSingleBold = regexp.MustCompile(`\*([^\s*](?:[^*]*[^\s*])?)\*`)
	reSlackStrike     = regexp.MustCompile(`~~(.+?)~~`)
	reSlackHeading    = regexp.MustCompile(`^#{1,6}\s+(.+)$`)
	reSlackImgTag     = regexp.MustCompile(`!\[([^\]]*)\]\(([^)]+)\)`)
	reSlackListBullet = regexp.MustCompile(`^([ \t]*)[-*][ \t]+(.+)$`)
	reSlackTableSep   = regexp.MustCompile(`^:?-+:?$`)
	reSlackLineFrag   = regexp.MustCompile(`^L\d+(?:-L?\d+)?$`)
	reSlackLineSuffix = regexp.MustCompile(`:\d+(?:-\d+)?$`)
)

// MarkdownToSlackMrkdwn converts standard Markdown to Slack mrkdwn format.
//
// Key conversions:
//   - **bold** → *bold*
//   - ***bold italic*** → *_bold italic_*
//   - ~~strike~~ → ~strike~
//   - [text](https://...) → <https://...|text>
//   - [file](file:///path#L10) → `file#L10` (Slack does not linkify file://)
//   - # Heading → *Heading*
//   - Markdown tables → Slack bullet points (• / ◦)
//   - Unordered lists (- / *) → Slack bullets (• / ◦)
//   - Horizontal rules (---) → ───
//   - Code blocks and inline code are preserved as-is.
func MarkdownToSlackMrkdwn(md string) string {
	// Split into code blocks vs non-code segments so we don't
	// accidentally convert syntax inside code.
	type segment struct {
		text   string
		isCode bool
	}

	var segments []segment
	rest := md
	for {
		loc := reSlackCodeBlock.FindStringIndex(rest)
		if loc == nil {
			segments = append(segments, segment{text: rest})
			break
		}
		if loc[0] > 0 {
			segments = append(segments, segment{text: rest[:loc[0]]})
		}
		segments = append(segments, segment{text: rest[loc[0]:loc[1]], isCode: true})
		rest = rest[loc[1]:]
	}

	var b strings.Builder
	b.Grow(len(md) + len(md)/8)

	for _, seg := range segments {
		if seg.isCode {
			b.WriteString(seg.text)
			continue
		}
		b.WriteString(convertSlackSegment(seg.text))
	}

	return b.String()
}

// convertSlackSegment converts a non-code Markdown segment to Slack mrkdwn,
// turning Markdown pipe tables into nested bullet points before applying
// inline/block formatting to surrounding lines.
func convertSlackSegment(s string) string {
	if !strings.Contains(s, "|") {
		return convertSlackInline(s)
	}

	lines := strings.Split(s, "\n")
	var out []string
	var plain []string

	flushPlain := func() {
		if len(plain) == 0 {
			return
		}
		out = append(out, convertSlackInline(strings.Join(plain, "\n")))
		plain = plain[:0]
	}

	for i := 0; i < len(lines); i++ {
		if i+2 < len(lines) {
			headers := splitSlackTableRow(lines[i])
			if len(headers) > 0 && isSlackTableSeparator(lines[i+1], len(headers)) {
				var rows [][]string
				j := i + 2
				for j < len(lines) && isSlackTableDataRow(lines[j]) {
					rows = append(rows, splitSlackTableRow(lines[j]))
					j++
				}
				if len(rows) > 0 {
					flushPlain()
					out = append(out, formatSlackTable(headers, rows)...)
					i = j - 1
					continue
				}
			}
		}
		plain = append(plain, lines[i])
	}
	flushPlain()

	return strings.Join(out, "\n")
}

// convertSlackInline converts inline and line-level Markdown formatting to
// Slack mrkdwn. Must NOT be called on code block content.
func convertSlackInline(s string) string {
	type placeholder struct {
		key     string
		content string
	}
	var phs []placeholder
	phIdx := 0

	nextPH := func(content string) string {
		key := "\x00SL" + strconv.Itoa(phIdx) + "\x00"
		phs = append(phs, placeholder{key: key, content: content})
		phIdx++
		return key
	}

	resolvePH := func(text string) string {
		for i := len(phs) - 1; i >= 0; i-- {
			if strings.Contains(text, phs[i].key) {
				text = strings.ReplaceAll(text, phs[i].key, phs[i].content)
			}
		}
		return text
	}

	// 1. Protect inline code spans.
	s = reSlackInlineCode.ReplaceAllStringFunc(s, func(m string) string {
		return nextPH(m) // keep as-is
	})

	// 2. Image tags → just the alt text or URL (Slack can't render inline images).
	s = reSlackImgTag.ReplaceAllStringFunc(s, func(m string) string {
		sm := reSlackImgTag.FindStringSubmatch(m)
		if sm[1] != "" {
			return sm[1]
		}
		return sm[2]
	})

	// 3. Bare <file://...> autolinks → inline code basename (Slack ignores file://).
	s = reSlackBareFile.ReplaceAllStringFunc(s, func(m string) string {
		sm := reSlackBareFile.FindStringSubmatch(m)
		if len(sm) < 2 {
			return m
		}
		return nextPH(formatSlackBareFileURL("file://" + sm[1]))
	})

	// 4. Links: clickable web schemes → <url|text>; local file:// / relative /
	//    custom schemes → clean inline code or plain label (no raw <file://...>).
	s = reSlackLink.ReplaceAllStringFunc(s, func(m string) string {
		sm := reSlackLink.FindStringSubmatch(m)
		if len(sm) < 3 {
			return m
		}
		label := resolvePH(sm[1])
		return nextPH(formatSlackLink(label, sm[2]))
	})

	// 5. Horizontal rules (---, ***, ___) before bold so ***** isn't mangled.
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if isSlackHRule(line) {
			lines[i] = "───"
		}
	}
	s = strings.Join(lines, "\n")

	// 6. Bold-italic: ***text*** → *_text_* (must precede bold)
	s = replaceSlackDelimited(s, reSlackBoldItalic, "*_", "_*", resolvePH)

	// 7. Bold: **text** → *text*
	s = replaceSlackDelimited(s, reSlackBold, "*", "*", resolvePH)

	// 8. Strikethrough: ~~text~~ → ~text~
	s = replaceSlackDelimited(s, reSlackStrike, "~", "~", resolvePH)

	// 9. Headings & unordered lists (line-by-line), plus CJK boundary spacing
	//    for any pre-existing single-asterisk Slack bold (*中文*).
	lines = strings.Split(s, "\n")
	for i, line := range lines {
		if m := reSlackHeading.FindStringSubmatch(line); m != nil {
			body := strings.TrimSpace(reSlackSingleBold.ReplaceAllString(m[1], "$1"))
			lines[i] = "*" + body + "*"
			continue
		}
		if m := reSlackListBullet.FindStringSubmatch(line); m != nil {
			line = slackBulletPrefix(m[1]) + m[2]
		}
		lines[i] = padSlackSingleAsteriskCJK(line)
	}
	s = strings.Join(lines, "\n")

	// Restore placeholders in reverse order so nested placeholders resolve cleanly.
	for i := len(phs) - 1; i >= 0; i-- {
		s = strings.Replace(s, phs[i].key, phs[i].content, 1)
	}

	return s
}

func isSlackClickableURL(u string) bool {
	lower := strings.ToLower(strings.TrimSpace(u))
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:")
}

func unwrapInlineCode(s string) string {
	if len(s) >= 2 && s[0] == '`' && s[len(s)-1] == '`' && strings.Count(s, "`") == 2 {
		return s[1 : len(s)-1]
	}
	return s
}

func isSlackBeforeDelimBoundary(r rune) bool {
	switch r {
	case '\n', '\r', ' ', '\t', '(', '[', '{', '"', '\'', '-', '/', '>':
		return true
	}
	return false
}

func isSlackAfterDelimBoundary(r rune) bool {
	switch r {
	case '\n', '\r', ' ', '\t', '.', ',', ':', ';', '!', '?', ')', ']', '}', '"', '\'', '-', '/':
		return true
	}
	return false
}

// replaceSlackDelimited converts Markdown delimited spans (**bold**, ***bi***,
// ~~strike~~) into Slack mrkdwn while enforcing Slack's parser constraints:
//   - No leading/trailing whitespace inside delimiters (* text * fails in Slack).
//   - Space outside delimiters when adjacent to CJK/word/full-width chars.
//   - Drop redundant *...* wrapping around a pure inline code span (*`code`*).
func replaceSlackDelimited(s string, re *regexp.Regexp, openDelim, closeDelim string, resolvePH func(string) string) string {
	matches := re.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + len(matches)*2)
	last := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		inner := s[m[2]:m[3]]
		b.WriteString(s[last:start])

		trimmed := strings.Trim(inner, " \t")
		if trimmed == "" {
			b.WriteString(inner)
			last = end
			continue
		}

		// Determine preceding/following runes relative to the emitted span.
		hasPrev := b.Len() > 0
		var prevRune rune
		if hasPrev {
			prevRune, _ = utf8.DecodeLastRuneInString(b.String())
		}
		hasNext := end < len(s)
		var nextRune rune
		if hasNext {
			nextRune, _ = utf8.DecodeRuneInString(s[end:])
		}

		// Skip redundant bold wrapper around a single inline code span (*`code`*).
		if openDelim == "*" && closeDelim == "*" {
			resolved := resolvePH(trimmed)
			if unwrapInlineCode(resolved) != resolved {
				if inner[0] == ' ' || inner[0] == '\t' {
					if hasPrev && !isSlackBeforeDelimBoundary(prevRune) {
						b.WriteByte(' ')
					}
				}
				b.WriteString(trimmed)
				if inner[len(inner)-1] == ' ' || inner[len(inner)-1] == '\t' {
					if hasNext && !isSlackAfterDelimBoundary(nextRune) {
						b.WriteByte(' ')
					}
				}
				last = end
				continue
			}
		}

		if hasPrev && !isSlackBeforeDelimBoundary(prevRune) {
			b.WriteByte(' ')
		}
		b.WriteString(openDelim)
		b.WriteString(trimmed)
		b.WriteString(closeDelim)
		if hasNext && !isSlackAfterDelimBoundary(nextRune) {
			b.WriteByte(' ')
		}

		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// padSlackSingleAsteriskCJK adds outer boundary spaces around single-asterisk
// *bold* spans that directly touch non-ASCII characters (CJK letters or
// full-width punctuation), while leaving ASCII expressions (e.g. a*b*c) intact.
func padSlackSingleAsteriskCJK(line string) string {
	if !strings.Contains(line, "*") {
		return line
	}
	matches := reSlackSingleBold.FindAllStringIndex(line, -1)
	if len(matches) == 0 {
		return line
	}

	var b strings.Builder
	b.Grow(len(line) + len(matches)*2)
	last := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		b.WriteString(line[last:start])

		if b.Len() > 0 {
			prevRune, _ := utf8.DecodeLastRuneInString(b.String())
			if prevRune >= utf8.RuneSelf {
				b.WriteByte(' ')
			}
		}
		b.WriteString(line[start:end])
		if end < len(line) {
			nextRune, _ := utf8.DecodeRuneInString(line[end:])
			if nextRune >= utf8.RuneSelf {
				b.WriteByte(' ')
			}
		}
		last = end
	}
	b.WriteString(line[last:])
	return b.String()
}

func splitFileTarget(target string) (cleanPath, base, lineRef string) {
	raw := target
	if strings.HasPrefix(strings.ToLower(raw), "file://") {
		raw = raw[len("file://"):]
	}
	if idx := strings.IndexByte(raw, '#'); idx >= 0 {
		frag := raw[idx+1:]
		raw = raw[:idx]
		if reSlackLineFrag.MatchString(frag) {
			lineRef = "#" + frag
		}
	}
	cleanPath = raw
	if unescaped, err := url.PathUnescape(raw); err == nil {
		cleanPath = unescaped
	}
	base = path.Base(cleanPath)
	if base == "." || base == "/" {
		base = ""
	}
	return cleanPath, base, lineRef
}

func formatSlackBareFileURL(target string) string {
	_, base, lineRef := splitFileTarget(target)
	if base == "" {
		return "`" + target + "`"
	}
	return "`" + base + lineRef + "`"
}

func formatSlackLink(label, target string) string {
	trimmedTarget := strings.TrimSpace(target)
	if isSlackClickableURL(trimmedTarget) {
		return "<" + trimmedTarget + "|" + unwrapInlineCode(label) + ">"
	}

	// Anchor-only links (#section) would look like Slack channel mentions if wrapped in <...>.
	if strings.HasPrefix(trimmedTarget, "#") {
		return label
	}

	isFileURL := strings.HasPrefix(strings.ToLower(trimmedTarget), "file://")
	isRelativePath := !strings.Contains(trimmedTarget, "://")
	if !isFileURL && !isRelativePath {
		// Other non-web schemes (conversation://, sidecar://, etc.): keep readable label only.
		return label
	}

	cleanPath, base, lineRef := splitFileTarget(trimmedTarget)
	trimmedLabel := strings.TrimSpace(label)
	unwrapped := unwrapInlineCode(trimmedLabel)
	wasCode := unwrapped != trimmedLabel
	if unwrapped == "" {
		if base != "" {
			return "`" + base + lineRef + "`"
		}
		return "`" + cleanPath + lineRef + "`"
	}

	// Compact file/path labels (e.g. "slack.go", "Makefile", "core/slack.go",
	// "slack.go:10-20") become clean inline code, preserving #L... line refs.
	looksLikeFile := wasCode ||
		(!strings.ContainsAny(unwrapped, " \t") &&
			(unwrapped == base || strings.ContainsAny(unwrapped, "./\\:")))
	if looksLikeFile {
		if lineRef != "" && !strings.Contains(unwrapped, "#L") && !reSlackLineSuffix.MatchString(unwrapped) {
			return "`" + unwrapped + lineRef + "`"
		}
		return "`" + unwrapped + "`"
	}

	// Descriptive prose labels (e.g. "Slack App Manifest", "Manifest", "配置文件"):
	// keep prose readable and attach a compact code reference unless already mentioned.
	ref := base
	if isRelativePath && cleanPath != "" {
		ref = cleanPath
	}
	if ref != "" && (base == "" || !strings.Contains(label, base)) && !strings.Contains(label, ref) {
		return label + " (`" + ref + lineRef + "`)"
	}
	return label
}

func isSlackHRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case ch:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

func slackBulletPrefix(indent string) string {
	width := 0
	for i := 0; i < len(indent); i++ {
		if indent[i] == '\t' {
			width += 2
		} else {
			width++
		}
	}
	switch {
	case width < 2:
		return "• "
	case width < 4:
		return "  ◦ "
	default:
		return "    ▪ "
	}
}

func splitSlackTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !strings.Contains(trimmed, "|") {
		return nil
	}
	if strings.HasPrefix(trimmed, "|") {
		trimmed = trimmed[1:]
	}
	if strings.HasSuffix(trimmed, "|") && !strings.HasSuffix(trimmed, `\|`) {
		trimmed = trimmed[:len(trimmed)-1]
	}

	var cells []string
	var cur strings.Builder
	inCode := false
	inAngle := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if ch == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if ch == '`' {
			inCode = !inCode
			cur.WriteByte(ch)
			continue
		}
		if !inCode {
			if ch == '<' && i+1 < len(trimmed) && trimmed[i+1] != ' ' && trimmed[i+1] != '\t' {
				inAngle = true
			} else if ch == '>' || ch == ' ' || ch == '\t' {
				inAngle = false
			}
		}
		if ch == '|' && !inCode && !inAngle {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}

func isSlackTableSeparator(line string, headerCols int) bool {
	cells := splitSlackTableRow(line)
	if len(cells) == 0 {
		return false
	}
	if headerCols == 1 && len(cells) == 1 && len(strings.Trim(cells[0], ":")) < 3 {
		return false
	}
	for _, c := range cells {
		if c == "" || !reSlackTableSep.MatchString(c) {
			return false
		}
	}
	return true
}

func isSlackTableDataRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !strings.Contains(trimmed, "|") {
		return false
	}
	if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ">") {
		return false
	}
	return !isSlackTableSeparator(trimmed, 0)
}

func formatSlackCellBold(cell string) string {
	if cell == "" || strings.ContainsAny(cell, "*`") {
		return cell
	}
	return "*" + cell + "*"
}

func formatSlackTable(headers []string, rows [][]string) []string {
	convHeaders := make([]string, len(headers))
	for i, h := range headers {
		convHeaders[i] = convertSlackInline(h)
	}

	var out []string
	for _, row := range rows {
		convRow := make([]string, len(row))
		for i, c := range row {
			convRow[i] = convertSlackInline(c)
		}

		switch len(convHeaders) {
		case 1:
			if len(convRow) > 0 && convRow[0] != "" {
				out = append(out, "• "+convRow[0])
			}
		case 2:
			var k, v string
			if len(convRow) > 0 {
				k = convRow[0]
			}
			if len(convRow) > 1 {
				v = convRow[1]
			}
			switch {
			case k != "" && v != "":
				out = append(out, "• "+formatSlackCellBold(k)+": "+v)
			case k != "":
				out = append(out, "• "+formatSlackCellBold(k))
			case v != "":
				out = append(out, "• "+v)
			}
		default:
			hasLead := len(convRow) > 0 && convRow[0] != ""
			if hasLead {
				out = append(out, "• "+formatSlackCellBold(convRow[0]))
			}
			start := 1
			if !hasLead {
				start = 0
			}
			firstEmitted := hasLead
			for j := start; j < len(convRow); j++ {
				if convRow[j] == "" {
					continue
				}
				prefix := "  ◦ "
				if !firstEmitted {
					prefix = "• "
					firstEmitted = true
				}
				if j < len(convHeaders) && convHeaders[j] != "" {
					out = append(out, prefix+formatSlackCellBold(convHeaders[j])+": "+convRow[j])
				} else {
					out = append(out, prefix+convRow[j])
				}
			}
		}
	}
	return out
}
