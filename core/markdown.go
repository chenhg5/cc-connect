package core

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	reCodeBlock  = regexp.MustCompile("(?s)```[a-zA-Z]*\n?(.*?)```")
	reInlineCode = regexp.MustCompile("`([^`]+)`")
	reBoldAst    = regexp.MustCompile(`\*\*(.+?)\*\*`)
	// An italic starts and ends next to a non-space, so "2 * 3 * 4" and "*.log *.tmp" stay literal.
	reItalicAst  = regexp.MustCompile(`\*([^\s*](?:[^*\n]*[^\s*])?)\*`)
	reStrike     = regexp.MustCompile(`~~(.+?)~~`)
	reLink       = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	reHeading    = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	reHorizontal = regexp.MustCompile(`(?m)^---+\s*$`)
	reBlockquote = regexp.MustCompile(`(?m)^>\s?`)
)

// StripMarkdown converts Markdown-formatted text to clean plain text.
// Useful for platforms that don't support Markdown rendering (WeChat, LINE, etc.).
//
// Note: the underscore forms of bold (`__bold__`) and italic (`_italic_`) are
// intentionally not stripped. The patterns `_..._` and `__...__` are
// indistinguishable from snake_case and dunder identifiers (`my_func_name`,
// Python's `__init__`), and stripping them silently corrupted code-related
// text into things like `myfuncname` or `init`. Agents reliably emit the
// asterisk forms (`**bold**`, `*italic*`), so dropping the underscore forms
// is the safe trade-off here. Inputs containing literal `_italic_` will keep
// their underscores; this is a small cosmetic loss vs. losing identifier
// integrity in TTS / LINE / WeChat output.
func StripMarkdown(s string) string {
	// Protect code from Markdown replacements.
	prefix := "\x00"
	for strings.Contains(s, prefix) {
		prefix += "\x00"
	}
	var code []string
	for _, re := range []*regexp.Regexp{reCodeBlock, reInlineCode} {
		// An inline span can enclose an already replaced code block.
		restore := strings.NewReplacer(code...)
		s = re.ReplaceAllStringFunc(s, func(match string) string {
			placeholder := prefix + strconv.Itoa(len(code)) + prefix
			code = append(code, placeholder, restore.Replace(re.FindStringSubmatch(match)[1]))
			return placeholder
		})
	}

	// Bold / italic / strikethrough — keep text
	s = reBoldAst.ReplaceAllString(s, "$1")
	s = reItalicAst.ReplaceAllString(s, "$1")
	s = reStrike.ReplaceAllString(s, "$1")

	// Links [text](url) → text (url)
	s = reLink.ReplaceAllString(s, "$1 ($2)")

	// Headings — remove # prefix
	s = reHeading.ReplaceAllString(s, "")

	// Horizontal rules
	s = reHorizontal.ReplaceAllString(s, "")

	// Blockquotes
	s = reBlockquote.ReplaceAllString(s, "")

	// Restore code before the existing whitespace cleanup.
	s = strings.NewReplacer(code...).Replace(s)

	// Collapse 3+ consecutive blank lines into 2
	s = regexp.MustCompile(`\n{3,}`).ReplaceAllString(s, "\n\n")

	return strings.TrimSpace(s)
}
