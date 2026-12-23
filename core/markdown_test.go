package core

import "testing"

func TestStripMarkdown(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		// Asterisk forms keep working — these are what agents typically emit.
		{"bold asterisk", "this is **bold** text", "this is bold text"},
		{"italic asterisk", "this is *italic* text", "this is italic text"},
		{"bold italic combined", "**bold** and *italic*", "bold and italic"},

		// Strikethrough, links, headings, code — unchanged behavior.
		{"strikethrough", "~~struck~~", "struck"},
		{"link", "[GitHub](https://github.com)", "GitHub (https://github.com)"},
		{"heading", "# Title\nbody", "Title\nbody"},
		{"inline code", "use `os.path.join`", "use os.path.join"},
		{"fenced code block", "```go\nfmt.Println(\"hi\")\n```", "fmt.Println(\"hi\")"},

		// Regression: code contents must stay literal.
		{"inline code cron", "Run `*/5 * * * *`", "Run */5 * * * *"},
		{"inline code multiplication", "Use `a*b*c`", "Use a*b*c"},
		{"fenced python code", "```python\n# comment\ndef f(**kwargs):\n    return g(**kwargs)\n```", "# comment\ndef f(**kwargs):\n    return g(**kwargs)"},
		{"bold around inline code", "**run `x`**", "run x"},
		{"inline code dollar", "Use `$1 * $2 * $3`", "Use $1 * $2 * $3"},
		{"fenced code dollar", "```sh\necho '$1 ** $2 **'\n```", "echo '$1 ** $2 **'"},
		{"inline code in link text", "[Use `a*b*c`](https://example.com)", "Use a*b*c (https://example.com)"},
		{"code placeholder collision", "\x000\x00 `a*b*c`", "\x000\x00 a*b*c"},
		{"fenced code with backticks", "```python\n# `a*b*c`\n```", "# `a*b*c`"},
		{"stray backticks around fenced code", "a ` b\n```\nx*y*z\n```\nc ` d", "a  b\nx*y*z\n\nc  d"},
		{"adjacent inline code", "`a`1`b`", "a1b"},
		{"code whitespace cleanup", " \n```\n  a\n\n\n\nb  \n```\n ", "a\n\nb"},

		// Regression: underscore forms must NOT be stripped, since the same
		// patterns appear in legitimate identifiers. Stripping them used to
		// produce e.g. "mysnakecase_var" and "init", corrupting code
		// references in TTS / LINE / WeChat output.
		{"snake_case identifier", "call my_func_name() to start", "call my_func_name() to start"},
		{"two-underscore snake_case", "use module_name_var here", "use module_name_var here"},
		{"python dunder", "Python's __init__ method", "Python's __init__ method"},
		{"version dunder", "the __version__ string", "the __version__ string"},
		{"single underscore identifier", "function_name", "function_name"},

		// Underscore-form bold/italic is now kept literal (rare in practice).
		{"underscore italic kept literal", "_italic_ text", "_italic_ text"},
		{"underscore bold kept literal", "__bold__ text", "__bold__ text"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := StripMarkdown(tt.in)
			if got != tt.want {
				t.Errorf("StripMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestStripMarkdown_LiteralAsterisks(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"multiplication", "The area is 2 * 3 * 4.", "The area is 2 * 3 * 4."},
		{"globs", "Delete *.log and *.tmp files", "Delete *.log and *.tmp files"},
		{"trailing globs", "Clean build/* and dist/*", "Clean build/* and dist/*"},
		{"bullet with italic", "* use *this* one", "* use this one"},
		{"italic", "an *important word* here", "an important word here"},
		{"one letter", "*a* and *b*", "a and b"},
		{"bold italic", "***both***", "both"},
		{"italic next to CJK", "这是*重点*内容", "这是重点内容"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StripMarkdown(tt.in); got != tt.want {
				t.Errorf("StripMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
