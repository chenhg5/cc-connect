package core

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Display math patterns matched outside fenced code blocks and inline code.
var (
	reDisplayDollar  = regexp.MustCompile(`(?s)\$\$(.+?)\$\$`)
	reDisplayBracket = regexp.MustCompile(`(?s)\\\[(.+?)\\\]`)
	reDisplayEnv     = regexp.MustCompile(`(?s)\\begin\{(equation\*?|align\*?|gather\*?|multline\*?)\}(.+?)\\end\{(equation\*?|align\*?|gather\*?|multline\*?)\}`)
	reInlineParen    = regexp.MustCompile(`(?s)\\\((.+?)\\\)`)
	reLatexFrac      = regexp.MustCompile(`\\(?:d|t)?frac`)
	reLatexSqrt      = regexp.MustCompile(`\\sqrt(?:\[[^\]]*\])?`)
	reLatexCmd       = regexp.MustCompile(`\\([a-zA-Z]+|[|,;:! ])`)
)

// ExtractDisplayMath finds display-level LaTeX blocks ($$...$$, \[...\], and
// top-level equation/align/gather/multline environments) outside fenced and
// inline code, replaces each with a numbered reference *(Eq. N)*, and returns
// the rewritten Markdown together with the raw LaTeX bodies in appearance order.
func ExtractDisplayMath(md string) (string, []string) {
	if !strings.ContainsAny(md, `$\\`) {
		return md, nil
	}

	// Split by fenced code blocks first so code is never touched.
	var blocks []string
	var out strings.Builder
	out.Grow(len(md))

	rest := md
	for {
		loc := reSlackCodeBlock.FindStringIndex(rest)
		if loc == nil {
			out.WriteString(extractDisplayMathSegment(rest, &blocks))
			break
		}
		if loc[0] > 0 {
			out.WriteString(extractDisplayMathSegment(rest[:loc[0]], &blocks))
		}
		out.WriteString(rest[loc[0]:loc[1]])
		rest = rest[loc[1]:]
	}

	if len(blocks) == 0 {
		return md, nil
	}
	return out.String(), blocks
}

func extractDisplayMathSegment(seg string, blocks *[]string) string {
	// Protect inline code spans with temporary placeholders while extracting display math.
	var codePH []string
	protected := reSlackInlineCode.ReplaceAllStringFunc(seg, func(m string) string {
		idx := len(codePH)
		codePH = append(codePH, m)
		return fmt.Sprintf("\x00DM%d\x00", idx)
	})

	type match struct {
		start int
		end   int
		body  string
	}

	var all []match
	for _, m := range reDisplayDollar.FindAllStringSubmatchIndex(protected, -1) {
		body := strings.TrimSpace(protected[m[2]:m[3]])
		if body == "" {
			continue
		}
		all = append(all, match{start: m[0], end: m[1], body: body})
	}
	for _, m := range reDisplayBracket.FindAllStringSubmatchIndex(protected, -1) {
		body := strings.TrimSpace(protected[m[2]:m[3]])
		if body == "" {
			continue
		}
		all = append(all, match{start: m[0], end: m[1], body: body})
	}
	for _, m := range reDisplayEnv.FindAllStringSubmatchIndex(protected, -1) {
		openEnv := protected[m[2]:m[3]]
		closeEnv := protected[m[6]:m[7]]
		if openEnv != closeEnv {
			continue
		}
		body := strings.TrimSpace(protected[m[0]:m[1]])
		all = append(all, match{start: m[0], end: m[1], body: body})
	}
	if len(all) == 0 {
		return seg
	}

	// Sort by start offset and skip overlaps (e.g. \begin{align} already inside $$...$$).
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && (all[j].start < all[j-1].start || (all[j].start == all[j-1].start && all[j].end > all[j-1].end)); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	var kept []match
	lastEnd := 0
	for _, m := range all {
		if m.start < lastEnd {
			continue
		}
		kept = append(kept, m)
		lastEnd = m.end
	}

	var b strings.Builder
	b.Grow(len(protected) + len(kept)*16)
	cursor := 0
	for _, m := range kept {
		b.WriteString(protected[cursor:m.start])
		*blocks = append(*blocks, m.body)
		eqNum := len(*blocks)
		if !strings.ContainsAny(m.body, "\r\n`") {
			fmt.Fprintf(&b, "*(Eq. %d)* `%s`", eqNum, m.body)
		} else {
			fmt.Fprintf(&b, "*(Eq. %d)*\n```tex\n%s\n```", eqNum, m.body)
		}
		cursor = m.end
	}
	b.WriteString(protected[cursor:])

	res := b.String()
	for i := len(codePH) - 1; i >= 0; i-- {
		res = strings.Replace(res, fmt.Sprintf("\x00DM%d\x00", i), codePH[i], 1)
	}
	return res
}

// replaceInlineLatexMath converts display/inline LaTeX expressions in a non-code
// Slack segment into readable Unicode math and wraps each result in a
// placeholder so later Markdown bold/italic rules never mangle `*` or `_`.
func replaceInlineLatexMath(s string, nextPH func(string) string) string {
	if !strings.ContainsAny(s, `$\\`) {
		return s
	}

	// Fallback for display blocks when PNG rendering is disabled or failed.
	s = reDisplayDollar.ReplaceAllStringFunc(s, func(m string) string {
		sm := reDisplayDollar.FindStringSubmatch(m)
		if len(sm) < 2 || strings.TrimSpace(sm[1]) == "" {
			return m
		}
		return nextPH(LatexToUnicode(sm[1]))
	})
	s = reDisplayBracket.ReplaceAllStringFunc(s, func(m string) string {
		sm := reDisplayBracket.FindStringSubmatch(m)
		if len(sm) < 2 || strings.TrimSpace(sm[1]) == "" {
			return m
		}
		return nextPH(LatexToUnicode(sm[1]))
	})
	s = reInlineParen.ReplaceAllStringFunc(s, func(m string) string {
		sm := reInlineParen.FindStringSubmatch(m)
		if len(sm) < 2 || strings.TrimSpace(sm[1]) == "" {
			return m
		}
		return nextPH(protectSlackInlineMath(LatexToUnicode(sm[1])))
	})

	// Single-dollar inline math ($...$), carefully avoiding currency like $5 or $100-$200.
	return replaceSingleDollarMath(s, nextPH)
}

// protectSlackInlineMath prevents Slack's client-side mrkdwn parser from
// swallowing literal `_` (unmappable subscripts like `_θ` or `_diff`) into
// _italic_ spans by wrapping only those fallback expressions in backticks.
func protectSlackInlineMath(rendered string) string {
	if strings.Contains(rendered, "_") && !strings.Contains(rendered, "`") && !strings.Contains(rendered, "\n") {
		return "`" + rendered + "`"
	}
	return rendered
}

func replaceSingleDollarMath(s string, nextPH func(string) string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	i := 0
	for i < n {
		if s[i] != '$' || (i > 0 && s[i-1] == '\\') || (i+1 < n && s[i+1] == '$') {
			b.WriteByte(s[i])
			i++
			continue
		}
		// Opening $ must not be followed by whitespace.
		if i+1 >= n || s[i+1] == ' ' || s[i+1] == '\t' || s[i+1] == '\n' || s[i+1] == '\r' {
			b.WriteByte(s[i])
			i++
			continue
		}
		// Find matching closing $ on the same line.
		j := i + 1
		found := -1
		for j < n && s[j] != '\n' && s[j] != '\r' {
			if s[j] == '$' && s[j-1] != '\\' {
				if j+1 < n && s[j+1] == '$' {
					break
				}
				// Closing $ must not be preceded by whitespace or followed by a digit.
				if s[j-1] != ' ' && s[j-1] != '\t' && (j+1 >= n || s[j+1] < '0' || s[j+1] > '9') {
					found = j
					break
				}
			}
			j++
		}
		if found < 0 {
			b.WriteByte(s[i])
			i++
			continue
		}
		inner := s[i+1 : found]
		if looksLikeCurrencySpan(inner) {
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteString(nextPH(protectSlackInlineMath(LatexToUnicode(inner))))
		i = found + 1
	}
	return b.String()
}

// looksLikeCurrencySpan rejects prose spans between two currency values such as
// "$5 to $10" or "$100–$200" that start with a digit and lack LaTeX math cues.
func looksLikeCurrencySpan(inner string) bool {
	if inner == "" {
		return true
	}
	if strings.ContainsAny(inner, `\^_=<>`) {
		return false
	}
	first, _ := utf8.DecodeRuneInString(inner)
	if unicode.IsDigit(first) {
		// Allow tiny pure numeric math like $0$ or $1+2$, reject currency ranges/prose.
		for _, r := range inner {
			if unicode.IsLetter(r) || r == ',' || r == '–' || r == '—' || r == '~' {
				return true
			}
		}
	}
	return false
}

// LatexToUnicode converts a LaTeX math expression into readable Unicode text
// suitable for Slack mrkdwn inline display or fallback rendering.
func LatexToUnicode(expr string) string {
	s := strings.TrimSpace(expr)
	if s == "" {
		return ""
	}

	// Strip outer display environments if present (fallback path).
	if m := reDisplayEnv.FindStringSubmatch(s); len(m) == 4 && m[1] == m[3] {
		s = strings.TrimSpace(m[2])
	}
	s = strings.ReplaceAll(s, `\\`, "\n")
	s = strings.ReplaceAll(s, "&=", "=")
	s = strings.ReplaceAll(s, "& =", "=")
	s = strings.ReplaceAll(s, " & ", " ")

	// Remove sizing/layout directives that have no Unicode equivalent.
	for _, drop := range []string{
		`\displaystyle`, `\textstyle`, `\scriptstyle`,
		`\nolimits`, `\limits`,
		`\left`, `\right`,
		`\Bigg`, `\bigg`, `\Big`, `\big`,
	} {
		s = strings.ReplaceAll(s, drop, "")
	}
	s = strings.ReplaceAll(s, `\qquad`, "  ")
	s = strings.ReplaceAll(s, `\quad`, " ")
	s = strings.ReplaceAll(s, `\,`, " ")
	s = strings.ReplaceAll(s, `\;`, " ")
	s = strings.ReplaceAll(s, `\:`, " ")
	s = strings.ReplaceAll(s, `\!`, "")
	s = strings.ReplaceAll(s, `\|`, "‖")

	// Styled font wrappers and combining accents (\bar, \hat, \tilde, \vec, \dot).
	s = expandFontMacro(s, `\mathbb`, mapBlackboard)
	s = expandFontMacro(s, `\mathcal`, mapCalligraphic)
	s = expandFontMacro(s, `\bar`, func(in string) string { return applyCombiningAccent(in, '\u0304') })
	s = expandFontMacro(s, `\overline`, func(in string) string { return applyCombiningAccent(in, '\u0304') })
	s = expandFontMacro(s, `\hat`, func(in string) string { return applyCombiningAccent(in, '\u0302') })
	s = expandFontMacro(s, `\widehat`, func(in string) string { return applyCombiningAccent(in, '\u0302') })
	s = expandFontMacro(s, `\tilde`, func(in string) string { return applyCombiningAccent(in, '\u0303') })
	s = expandFontMacro(s, `\widetilde`, func(in string) string { return applyCombiningAccent(in, '\u0303') })
	s = expandFontMacro(s, `\vec`, func(in string) string { return applyCombiningAccent(in, '\u20d7') })
	s = expandFontMacro(s, `\dot`, func(in string) string { return applyCombiningAccent(in, '\u0307') })
	for _, unwrap := range []string{`\text`, `\textrm`, `\textit`, `\textbf`, `\mathrm`, `\mathbf`, `\mathit`, `\mathsf`, `\mathtt`, `\bm`, `\boldsymbol`, `\operatorname`} {
		s = expandFontMacro(s, unwrap, func(in string) string { return in })
	}

	// Fractions & square roots (iterate up to 3 levels for simple nesting).
	for pass := 0; pass < 3; pass++ {
		next := expandFractions(s)
		next = expandSqrt(next)
		if next == s {
			break
		}
		s = next
	}

	// Replace Greek letters, operators, arrows, relations.
	s = reLatexCmd.ReplaceAllStringFunc(s, func(tok string) string {
		if rep, ok := latexSymbols[tok]; ok {
			return rep
		}
		// Keep standard math function names without leading backslash (e.g. \log -> log).
		if _, ok := latexFuncNames[tok]; ok {
			return tok[1:]
		}
		return tok
	})

	// Convert ^ and _ groups into Unicode superscripts/subscripts where crisp.
	s = convertScripts(s)

	// Replace raw ASCII `*` with mathematical asterisk `∗` (U+2217) so Slack's
	// client-side *bold* parser never swallows two math asterisks on one line.
	s = strings.ReplaceAll(s, "*", "∗")

	// Remove leftover grouping braces while preserving escaped braces.
	s = strings.ReplaceAll(s, `\{`, "\x00LB\x00")
	s = strings.ReplaceAll(s, `\}`, "\x00RB\x00")
	s = strings.ReplaceAll(s, "{", "")
	s = strings.ReplaceAll(s, "}", "")
	s = strings.ReplaceAll(s, "\x00LB\x00", "{")
	s = strings.ReplaceAll(s, "\x00RB\x00", "}")

	// Collapse extra horizontal spaces per line.
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = strings.Join(strings.Fields(ln), " ")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func readBracedArg(s string, pos int) (arg string, next int, ok bool) {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	if pos >= len(s) || s[pos] != '{' {
		return "", pos, false
	}
	depth := 0
	for i := pos; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[pos+1 : i], i + 1, true
			}
		}
	}
	return "", pos, false
}

func expandFontMacro(s, macro string, fn func(string) string) string {
	if !strings.Contains(s, macro) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		idx := strings.Index(s[i:], macro)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		pos := i + idx
		after := pos + len(macro)
		// Ensure full command boundary (don't match \textrm inside \text).
		if after < len(s) && ((s[after] >= 'a' && s[after] <= 'z') || (s[after] >= 'A' && s[after] <= 'Z')) {
			b.WriteString(s[i:after])
			i = after
			continue
		}
		arg, next, ok := readBracedArg(s, after)
		if !ok {
			b.WriteString(s[i:after])
			i = after
			continue
		}
		b.WriteString(s[i:pos])
		b.WriteString(fn(arg))
		i = next
	}
	return b.String()
}

func expandFractions(s string) string {
	if !strings.Contains(s, "frac") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		loc := reLatexFrac.FindStringIndex(s[i:])
		if loc == nil {
			b.WriteString(s[i:])
			break
		}
		pos := i + loc[0]
		after := i + loc[1]
		num, p1, ok1 := readBracedArg(s, after)
		den, p2, ok2 := readBracedArg(s, p1)
		if !ok1 || !ok2 {
			b.WriteString(s[i:after])
			i = after
			continue
		}
		b.WriteString(s[i:pos])
		b.WriteString(wrapFracPart(strings.TrimSpace(num)))
		b.WriteByte('/')
		b.WriteString(wrapFracPart(strings.TrimSpace(den)))
		i = p2
	}
	return b.String()
}

func wrapFracPart(p string) string {
	if p == "" {
		return p
	}
	if strings.ContainsAny(p, " +-*/=") {
		return "(" + p + ")"
	}
	return p
}

func expandSqrt(s string) string {
	if !strings.Contains(s, `\sqrt`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		loc := reLatexSqrt.FindStringIndex(s[i:])
		if loc == nil {
			b.WriteString(s[i:])
			break
		}
		pos := i + loc[0]
		after := i + loc[1]
		arg, next, ok := readBracedArg(s, after)
		if !ok {
			b.WriteString(s[i:after])
			i = after
			continue
		}
		b.WriteString(s[i:pos])
		arg = strings.TrimSpace(arg)
		if utf8.RuneCountInString(arg) <= 1 {
			b.WriteString("√" + arg)
		} else {
			b.WriteString("√(" + arg + ")")
		}
		i = next
	}
	return b.String()
}

func convertScripts(s string) string {
	if !strings.ContainsAny(s, "^_") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		ch := s[i]
		if (ch != '^' && ch != '_') || (i > 0 && s[i-1] == '\\') {
			b.WriteByte(ch)
			i++
			continue
		}
		var raw string
		var next int
		if arg, n, ok := readBracedArg(s, i+1); ok {
			raw, next = strings.TrimSpace(arg), n
		} else if i+1 < len(s) {
			r, sz := utf8.DecodeRuneInString(s[i+1:])
			raw, next = string(r), i+1+sz
		} else {
			b.WriteByte(ch)
			i++
			continue
		}

		table := unicodeSub
		if ch == '^' {
			table = unicodeSup
		}
		if utf8.RuneCountInString(raw) <= 3 {
			if mapped, ok := mapAllRunes(raw, table); ok {
				b.WriteString(mapped)
				i = next
				continue
			}
		}
		if ch == '^' && raw == "*" {
			b.WriteString("∗")
		} else if ch == '^' && utf8.RuneCountInString(raw) > 1 {
			b.WriteString("^(" + raw + ")")
		} else {
			b.WriteByte(ch)
			b.WriteString(raw)
		}
		i = next
	}
	return b.String()
}

func mapAllRunes(s string, table map[rune]rune) (string, bool) {
	if s == "" {
		return "", false
	}
	var b strings.Builder
	for _, r := range s {
		m, ok := table[r]
		if !ok {
			return "", false
		}
		b.WriteRune(m)
	}
	return b.String(), true
}

func applyCombiningAccent(s string, accent rune) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Resolve a single LaTeX symbol like \alpha before attaching combining mark.
	if rep, ok := latexSymbols[s]; ok {
		return rep + string(accent)
	}
	if utf8.RuneCountInString(s) == 1 {
		return s + string(accent)
	}
	return s
}

func mapBlackboard(s string) string {
	var b strings.Builder
	for _, r := range s {
		if m, ok := blackboardMap[r]; ok {
			b.WriteRune(m)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func mapCalligraphic(s string) string {
	var b strings.Builder
	for _, r := range s {
		if m, ok := calligraphicMap[r]; ok {
			b.WriteRune(m)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var blackboardMap = map[rune]rune{
	'C': 'ℂ', 'E': '𝔼', 'H': 'ℍ', 'I': '𝕀', 'N': 'ℕ', 'P': 'ℙ', 'Q': 'ℚ', 'R': 'ℝ', 'Z': 'ℤ', '1': '𝟙',
}

var calligraphicMap = map[rune]rune{
	'A': '𝒜', 'B': 'ℬ', 'C': '𝒞', 'D': '𝒟', 'E': 'ℰ', 'F': 'ℱ', 'G': '𝒢', 'H': 'ℋ',
	'I': 'ℐ', 'J': '𝒥', 'K': '𝒦', 'L': 'ℒ', 'M': 'ℳ', 'N': '𝒩', 'O': '𝒪', 'P': '𝒫',
	'Q': '𝒬', 'R': 'ℛ', 'S': '𝒮', 'T': '𝒯', 'U': '𝒰', 'V': '𝒱', 'W': '𝒲', 'X': '𝒳',
	'Y': '𝒴', 'Z': '𝒵',
}

var unicodeSup = map[rune]rune{
	'0': '⁰', '1': '¹', '2': '²', '3': '³', '4': '⁴', '5': '⁵', '6': '⁶', '7': '⁷', '8': '⁸', '9': '⁹',
	'+': '⁺', '-': '⁻', '=': '⁼', '(': '⁽', ')': '⁾', '*': '∗', '\'': '′', '⊤': 'ᵀ',
	'a': 'ᵃ', 'b': 'ᵇ', 'c': 'ᶜ', 'd': 'ᵈ', 'e': 'ᵉ', 'f': 'ᶠ', 'g': 'ᵍ', 'h': 'ʰ', 'i': 'ⁱ',
	'j': 'ʲ', 'k': 'ᵏ', 'l': 'ˡ', 'm': 'ᵐ', 'n': 'ⁿ', 'o': 'ᵒ', 'p': 'ᵖ', 'r': 'ʳ', 's': 'ˢ',
	't': 'ᵗ', 'u': 'ᵘ', 'v': 'ᵛ', 'w': 'ʷ', 'x': 'ˣ', 'y': 'ʸ', 'z': 'ᶻ',
	'A': 'ᴬ', 'B': 'ᴮ', 'D': 'ᴰ', 'E': 'ᴱ', 'G': 'ᴳ', 'H': 'ᴴ', 'I': 'ᴵ', 'J': 'ᴶ', 'K': 'ᴷ',
	'L': 'ᴸ', 'M': 'ᴹ', 'N': 'ᴺ', 'O': 'ᴼ', 'P': 'ᴾ', 'R': 'ᴿ', 'T': 'ᵀ', 'U': 'ᵁ', 'V': 'ⱽ', 'W': 'ᵂ',
	'β': 'ᵝ', 'γ': 'ᵞ', 'δ': 'ᵟ', 'ε': 'ᵋ', 'θ': 'ᶿ', 'ι': 'ᶥ', 'φ': 'ᵠ', 'χ': 'ᵡ',
}

var unicodeSub = map[rune]rune{
	'0': '₀', '1': '₁', '2': '₂', '3': '₃', '4': '₄', '5': '₅', '6': '₆', '7': '₇', '8': '₈', '9': '₉',
	'+': '₊', '-': '₋', '=': '₌', '(': '₍', ')': '₎',
	'a': 'ₐ', 'e': 'ₑ', 'h': 'ₕ', 'i': 'ᵢ', 'j': 'ⱼ', 'k': 'ₖ', 'l': 'ₗ', 'm': 'ₘ',
	'n': 'ₙ', 'o': 'ₒ', 'p': 'ₚ', 'r': 'ᵣ', 's': 'ₛ', 't': 'ₜ', 'u': 'ᵤ', 'v': 'ᵥ', 'x': 'ₓ',
	'β': 'ᵦ', 'γ': 'ᵧ', 'ρ': 'ᵨ', 'φ': 'ᵩ', 'χ': 'ᵪ',
}

var latexFuncNames = map[string]struct{}{
	`\sin`: {}, `\cos`: {}, `\tan`: {}, `\cot`: {}, `\sec`: {}, `\csc`: {},
	`\arcsin`: {}, `\arccos`: {}, `\arctan`: {}, `\sinh`: {}, `\cosh`: {}, `\tanh`: {},
	`\log`: {}, `\ln`: {}, `\exp`: {}, `\lim`: {}, `\sup`: {}, `\inf`: {},
	`\max`: {}, `\min`: {}, `\arg`: {}, `\argmax`: {}, `\argmin`: {}, `\det`: {},
	`\dim`: {}, `\gcd`: {}, `\ker`: {}, `\Pr`: {}, `\deg`: {}, `\mod`: {}, `\pmod`: {},
}

var latexSymbols = map[string]string{
	// Greek lowercase
	`\alpha`: "α", `\beta`: "β", `\gamma`: "γ", `\delta`: "δ", `\epsilon`: "ε", `\varepsilon`: "ε",
	`\zeta`: "ζ", `\eta`: "η", `\theta`: "θ", `\vartheta`: "θ", `\iota`: "ι", `\kappa`: "κ",
	`\lambda`: "λ", `\mu`: "μ", `\nu`: "ν", `\xi`: "ξ", `\pi`: "π", `\varpi`: "ϖ",
	`\rho`: "ρ", `\varrho`: "ρ", `\sigma`: "σ", `\varsigma`: "ς", `\tau`: "τ", `\upsilon`: "υ",
	`\phi`: "φ", `\varphi`: "φ", `\chi`: "χ", `\psi`: "ψ", `\omega`: "ω",
	// Greek uppercase
	`\Gamma`: "Γ", `\Delta`: "Δ", `\Theta`: "Θ", `\Lambda`: "Λ", `\Xi`: "Ξ",
	`\Pi`: "Π", `\Sigma`: "Σ", `\Upsilon`: "Υ", `\Phi`: "Φ", `\Psi`: "Ψ", `\Omega`: "Ω",
	// Relations & operators
	`\le`: "≤", `\leq`: "≤", `\ge`: "≥", `\geq`: "≥", `\ne`: "≠", `\neq`: "≠",
	`\approx`: "≈", `\equiv`: "≡", `\sim`: "∼", `\simeq`: "≃", `\cong`: "≅", `\propto`: "∝",
	`\ll`: "≪", `\gg`: "≫", `\pm`: "±", `\mp`: "∓", `\times`: "×", `\div`: "÷",
	`\cdot`: "·", `\cdots`: "⋯", `\ldots`: "…", `\dots`: "…", `\circ`: "∘",
	`\otimes`: "⊗", `\oplus`: "⊕", `\odot`: "⊙", `\star`: "⋆", `\ast`: "*",
	// Sets & logic
	`\in`: "∈", `\notin`: "∉", `\ni`: "∋", `\subset`: "⊂", `\subseteq`: "⊆",
	`\supset`: "⊃", `\supseteq`: "⊇", `\cup`: "∪", `\cap`: "∩", `\setminus`: "∖",
	`\emptyset`: "∅", `\varnothing`: "∅",
	`\forall`: "∀", `\exists`: "∃", `\neg`: "¬", `\lnot`: "¬", `\land`: "∧", `\wedge`: "∧",
	`\lor`: "∨", `\vee`: "∨", `\top`: "⊤", `\bot`: "⊥", `\perp`: "⊥",
	// Calculus & big operators
	`\nabla`: "∇", `\partial`: "∂", `\infty`: "∞", `\sum`: "∑", `\prod`: "∏",
	`\int`: "∫", `\iint`: "∬", `\oint`: "∮", `\ell`: "ℓ", `\hbar`: "ℏ", `\dagger`: "†",
	// Arrows
	`\to`: "→", `\rightarrow`: "→", `\leftarrow`: "←", `\gets`: "←", `\leftrightarrow`: "↔",
	`\Rightarrow`: "⇒", `\implies`: "⇒", `\Leftarrow`: "⇐", `\Leftrightarrow`: "⇔", `\iff`: "⇔",
	`\mapsto`: "↦", `\uparrow`: "↑", `\downarrow`: "↓",
	// Delimiters & misc
	`\mid`: "|", `\langle`: "⟨", `\rangle`: "⟩", `\lfloor`: "⌊", `\rfloor`: "⌋",
	`\lceil`: "⌈", `\rceil`: "⌉", `\angle`: "∠", `\triangle`: "△", `\checkmark`: "✓",
	`\ `: " ",
}
