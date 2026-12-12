// Package imfixture holds shared message contracts for adapter tests only.
// It contains no platform renderer and is not imported by production code.
package imfixture

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Case describes user-visible content, independently of wire formatting.
// Fragments must survive in order, including literal code characters.
// Links are destinations and need not be visible as text on rich platforms.
type Case struct {
	Name      string
	Body      string
	Fragments []string
	Links     []string
	// Code is the literal content of inline/fenced code regions, without
	// delimiters, their separator newline, or fence language metadata. Rich adapters can check the
	// decoded regions independently of surrounding presentation.
	Code  []string
	Exact bool
}

// Cases returns fresh values so one adapter cannot change another's contract.
func Cases() []Case {
	return []Case{
		{Name: "unicode_plain", Body: "发布完成 ✅ 差异 → café 日本語", Fragments: []string{"发布完成 ✅", "差异 → café 日本語"}, Exact: true},
		{Name: "paragraphs", Body: "第一段。\n第二行。\n\n第三段。", Fragments: []string{"第一段。", "第二行。", "第三段。"}},
		{Name: "heading_emphasis", Body: "# Release 状态\n\n**Ready** and *reviewed*.", Fragments: []string{"Release 状态", "Ready", "reviewed"}},
		{Name: "list_quote", Body: "- First task\n- Second task\n\n> Keep this warning", Fragments: []string{"First task", "Second task", "Keep this warning"}},
		{Name: "link_destination", Body: "See [差异](https://example.invalid/diff?from=one&to=two) before continuing.", Fragments: []string{"See", "差异", "before continuing."}, Links: []string{"https://example.invalid/diff?from=one&to=two"}},
		{Name: "inline_code", Body: "Keep `user_id` and `a*b` exactly.", Fragments: []string{"Keep", "user_id", "a*b", "exactly."}},
		{Name: "inline_code_operators", Body: "Keep `a*b*c` and `fn(*args, **kwargs)` unchanged.", Fragments: []string{"Keep", "a*b*c", "fn(*args, **kwargs)", "unchanged."}, Code: []string{"a*b*c", "fn(*args, **kwargs)"}},
		{Name: "fenced_python3", Body: "```python3\nfn(*args, **kwargs)\nproduct = a*b*c\n```", Fragments: []string{"fn(*args, **kwargs)", "product = a*b*c"}, Code: []string{"fn(*args, **kwargs)\nproduct = a*b*c"}},
		{Name: "fenced_cpp", Body: "```c++\nauto product = a*b*c;\nstd::cout << \"**literal**\";\n```", Fragments: []string{"auto product = a*b*c;", "std::cout << \"**literal**\";"}, Code: []string{"auto product = a*b*c;\nstd::cout << \"**literal**\";"}},
		{Name: "fenced_code", Body: "```go\nresult := a * b * c\nfmt.Println(\"<tag> & **literal** [x](y)\")\n```", Fragments: []string{"result := a * b * c", "fmt.Println(\"<tag> & **literal** [x](y)\")"}},
		{Name: "table", Body: "| Name | State |\n| --- | --- |\n| alpha | ready |\n| beta | held |", Fragments: []string{"Name", "State", "alpha", "ready", "beta", "held"}},
	}
}

// Check verifies preservation, not visual parity or absence of raw Markdown.
// Adapters decode their actual HTTP payload and supply the visible content and
// destination-bearing representation separately. Nothing calls the renderer
// again to compute its own expected output.
func (c Case) Check(t *testing.T, visible, destinations string) {
	t.Helper()
	if !utf8.ValidString(visible) {
		t.Fatal("outbound content is not valid UTF-8")
	}
	if c.Exact && visible != c.Body {
		t.Errorf("plain content changed: got %q, want %q", visible, c.Body)
	}
	rest := visible
	for _, fragment := range c.Fragments {
		index := strings.Index(rest, fragment)
		if index < 0 {
			t.Errorf("missing or reordered fragment %q in %q", fragment, visible)
			break
		}
		rest = rest[index+len(fragment):]
	}
	for _, link := range c.Links {
		if !strings.Contains(destinations, link) {
			t.Errorf("lost link destination %q in %q", link, destinations)
		}
	}
}
