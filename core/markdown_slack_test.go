package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestMarkdownToSlackMrkdwn(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "bold conversion",
			input: "This is **bold** text",
			want:  "This is *bold* text",
		},
		{
			name:  "bold-italic conversion",
			input: "This is ***bold italic*** text",
			want:  "This is *_bold italic_* text",
		},
		{
			name:  "strikethrough",
			input: "This is ~~deleted~~ text",
			want:  "This is ~deleted~ text",
		},
		{
			name:  "link conversion",
			input: "Check [Google](https://google.com) out",
			want:  "Check <https://google.com|Google> out",
		},
		{
			name:  "heading",
			input: "# Title\n## Subtitle",
			want:  "*Title*\n*Subtitle*",
		},
		{
			name:  "inline code preserved",
			input: "Use `**not bold**` here",
			want:  "Use `**not bold**` here",
		},
		{
			name:  "code block preserved",
			input: "Before\n```go\nfmt.Println(\"**hello**\")\n```\nAfter **bold**",
			want:  "Before\n```go\nfmt.Println(\"**hello**\")\n```\nAfter *bold*",
		},
		{
			name:  "multiple bold in one line",
			input: "**first** and **second**",
			want:  "*first* and *second*",
		},
		{
			name:  "mixed formatting",
			input: "**bold** and ~~strike~~ and [link](http://x.com)",
			want:  "*bold* and ~strike~ and <http://x.com|link>",
		},
		{
			name:  "no formatting",
			input: "Plain text here",
			want:  "Plain text here",
		},
		{
			name:  "image tag",
			input: "See ![screenshot](http://img.png) here",
			want:  "See screenshot here",
		},
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
		{
			name:  "file link stripped of raw angle brackets",
			input: "Edit [slack.go](file:///workspace/platform/slack/slack.go) now",
			want:  "Edit `slack.go` now",
		},
		{
			name:  "file link with line range",
			input: "See [slack.go](file:///workspace/platform/slack/slack.go#L42-L58)",
			want:  "See `slack.go#L42-L58`",
		},
		{
			name:  "file link already containing line suffix does not duplicate",
			input: "See [slack.go:42-58](file:///workspace/platform/slack/slack.go#L42-L58)",
			want:  "See `slack.go:42-58`",
		},
		{
			name:  "file link with backticked label avoids double backticks and placeholder leak",
			input: "See [`slack.go`](file:///workspace/platform/slack/slack.go#L10)",
			want:  "See `slack.go#L10`",
		},
		{
			name:  "web link with backticked label resolves nested placeholder cleanly",
			input: "Uses [`cc-connect`](https://github.com/example/cc-connect)",
			want:  "Uses <https://github.com/example/cc-connect|cc-connect>",
		},
		{
			name:  "file link with descriptive prose label",
			input: "Read [the Slack guide](file:///workspace/docs/slack-guide.md#L12) and [配置文件](file:///workspace/config.toml#L8)",
			want:  "Read the Slack guide (`slack-guide.md#L12`) and 配置文件 (`config.toml#L8`)",
		},
		{
			name:  "extensionless filename link matches basename",
			input: "Run [Makefile](file:///workspace/Makefile#L15)",
			want:  "Run `Makefile#L15`",
		},
		{
			name:  "relative file link and anchor and custom scheme",
			input: "See [Manifest](examples/manifest.yaml), [Top](#top), and [Thread](conversation://abc-123)",
			want:  "See Manifest (`examples/manifest.yaml`), Top, and Thread",
		},
		{
			name:  "bare file autolink",
			input: "Saved to <file:///workspace/out/report.md#L5>",
			want:  "Saved to `report.md#L5`",
		},
		{
			name:  "mailto and tel links remain clickable",
			input: "Contact [Team](mailto:team@example.com) or [Call](tel:+1234567890)",
			want:  "Contact <mailto:team@example.com|Team> or <tel:+1234567890|Call>",
		},
		{
			name:  "heading with bold does not double-wrap asterisks",
			input: "### **Summary**\n## **Step 1**: Overview\n### 2 * 3 = 6",
			want:  "*Summary*\n*Step 1: Overview*\n*2 * 3 = 6*",
		},
		{
			name:  "unordered lists convert to Slack bullets",
			input: "- First **item**\n  - Nested [a.go](file:///repo/a.go)\n    * Deep item\n* Second item",
			want:  "• First *item*\n  ◦ Nested `a.go`\n    ▪ Deep item\n• Second item",
		},
		{
			name:  "horizontal rules convert cleanly",
			input: "Above\n---\nMiddle\n*****\nBelow",
			want:  "Above\n───\nMiddle\n───\nBelow",
		},
		{
			name: "two-column table converts to compact Slack bullets",
			input: strings.Join([]string{
				"Settings:",
				"",
				"| Option | Description |",
				"| --- | --- |",
				"| `MODE` | Sets **compact** output |",
				"| Async ACK | Fixes [slack.go](file:///repo/slack.go#L99) |",
				"",
				"Done.",
			}, "\n"),
			want: strings.Join([]string{
				"Settings:",
				"",
				"• `MODE`: Sets *compact* output",
				"• *Async ACK*: Fixes `slack.go#L99`",
				"",
				"Done.",
			}, "\n"),
		},
		{
			name: "three-column table converts to nested Slack bullets",
			input: strings.Join([]string{
				"| Feature | Status | Link |",
				"| --- | :---: | ---: |",
				"| **Async ACK** | Done | [PR #1](https://example.com/pr/1) |",
				"| Dedup `10m` | Done | [slack.go](file:///repo/slack.go) |",
			}, "\n"),
			want: strings.Join([]string{
				"• *Async ACK*",
				"  ◦ *Status*: Done",
				"  ◦ *Link*: <https://example.com/pr/1|PR #1>",
				"• Dedup `10m`",
				"  ◦ *Status*: Done",
				"  ◦ *Link*: `slack.go`",
			}, "\n"),
		},
		{
			name: "table preserves pipes inside code spans, escaped pipes, and Slack links",
			input: strings.Join([]string{
				"| Expr | Result |",
				"| --- | --- |",
				"| `a | b` | a \\| b |",
				"| Docs | <https://example.com|Example> |",
			}, "\n"),
			want: strings.Join([]string{
				"• `a | b`: a | b",
				"• *Docs*: <https://example.com|Example>",
			}, "\n"),
		},
		{
			name: "table and file links inside fenced code block stay untouched",
			input: strings.Join([]string{
				"```markdown",
				"| Col1 | Col2 |",
				"| --- | --- |",
				"| [a.go](file:///repo/a.go) | **raw** |",
				"```",
				"- After **block**",
			}, "\n"),
			want: strings.Join([]string{
				"```markdown",
				"| Col1 | Col2 |",
				"| --- | --- |",
				"| [a.go](file:///repo/a.go) | **raw** |",
				"```",
				"• After *block*",
			}, "\n"),
		},
		{
			name:  "code block with non-alpha language tag preserved",
			input: "```c++\nint x = **p;\n```\n**after**",
			want:  "```c++\nint x = **p;\n```\n*after*",
		},
		{
			name:  "bold with inner whitespace hoists spaces outside asterisks",
			input: "Keep ** bold ** and **trimmed ** and ** lead** clean",
			want:  "Keep *bold* and *trimmed* and *lead* clean",
		},
		{
			name:  "bold and strike adjacent to CJK and full-width punctuation get outer spaces",
			input: "把**真正赢过的地方**和**不如人家的地方**摊开；**上手门槛**：很低（~~旧方案~~）",
			want:  "把 *真正赢过的地方* 和 *不如人家的地方* 摊开； *上手门槛* ：很低（ ~旧方案~ ）",
		},
		{
			name:  "bold wrapping pure inline code or file link drops redundant asterisks",
			input: "Check **`cc-connect`** and **[slack.go](file:///repo/slack.go#L10)** now",
			want:  "Check `cc-connect` and `slack.go#L10` now",
		},
		{
			name:  "pre-existing single-asterisk Slack bold adjacent to CJK gets outer spaces without breaking ASCII math",
			input: "把*重点*讲清楚，*说明*：2 * 3 * 4 and foo*bar*baz",
			want:  "把 *重点* 讲清楚， *说明* ：2 * 3 * 4 and foo*bar*baz",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MarkdownToSlackMrkdwn(tt.input)
			if got != tt.want {
				t.Errorf("MarkdownToSlackMrkdwn(%q)\n  got:  %q\n  want: %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestMarkdownToSlackMrkdwn_ManyPlaceholders(t *testing.T) {
	// Regression test: previously placeholder keys used rune('0'+phIdx), which
	// overflowed into '<', '>', '[', '`', '~' once a message had >10 code spans
	// or links and corrupted output.
	var parts []string
	var wantParts []string
	for i := 0; i < 60; i++ {
		if i%2 == 0 {
			parts = append(parts, fmt.Sprintf("`code_%d`", i))
			wantParts = append(wantParts, fmt.Sprintf("`code_%d`", i))
		} else {
			parts = append(parts, fmt.Sprintf("[f%d.go](file:///repo/f%d.go#L%d)", i, i, i))
			wantParts = append(wantParts, fmt.Sprintf("`f%d.go#L%d`", i, i))
		}
	}
	input := strings.Join(parts, " ") + " and **bold**"
	want := strings.Join(wantParts, " ") + " and *bold*"

	got := MarkdownToSlackMrkdwn(input)
	if got != want {
		t.Fatalf("MarkdownToSlackMrkdwn corrupted >10 placeholders:\n  got:  %q\n  want: %q", got, want)
	}
	if strings.Contains(got, "\x00") {
		t.Fatalf("MarkdownToSlackMrkdwn leaked NUL placeholder marker in %q", got)
	}
}
