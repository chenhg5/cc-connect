package core

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitMessageCodeFenceAwareNestedFenceBudget(t *testing.T) {
	for _, tc := range []struct {
		name, marker, info, body, close string
		limit                           int
	}{
		{"nested example", "````", "markdown", "```javascript\nconsole.log(1)\n```", "````", 23},
		{"info is not a closer", "```", "md", "```go\n" + strings.Repeat("界", 32), "```", 18},
		{"longer closing run", "```", "go", strings.Repeat("a", 44), "`````", 22},
		{"tilde fence", "~~~~", "md", "```\n~~~\n" + strings.Repeat("b", 45), "~~~~", 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := tc.marker + tc.info
			text := open + "\n" + tc.body + "\n" + tc.close
			chunks := SplitMessageCodeFenceAware(text, tc.limit)
			if len(chunks) < 2 {
				t.Fatalf("expected multiple chunks, got %q", chunks)
			}
			var got strings.Builder
			for i, chunk := range chunks {
				if n := utf8.RuneCountInString(chunk); n > tc.limit {
					t.Errorf("chunk %d: got %d runes, limit %d: %q", i, n, tc.limit, chunk)
				}
				closer := tc.marker
				if i == len(chunks)-1 {
					closer = tc.close
				}
				inner, ok := strings.CutPrefix(chunk, open+"\n")
				if !ok {
					t.Fatalf("lost opening fence: %q", chunk)
				}
				inner, ok = strings.CutSuffix(inner, "\n"+closer)
				if !ok {
					t.Fatalf("wrong closing fence: %q", chunk)
				}
				got.WriteString(strings.ReplaceAll(inner, "\n", ""))
			}
			if got.String() != strings.ReplaceAll(tc.body, "\n", "") {
				t.Fatalf("changed code: %q", chunks)
			}
		})
	}
}

func TestSplitMessageCodeFenceAware_LiteralRunsAtChunkCuts(t *testing.T) {
	const open = "```md\n"
	const close = "\n```"
	for _, body := range []string{"```go", "abc```", "中中中````````"} {
		chunks := SplitMessageCodeFenceAware(open+body+close, 13)
		var got strings.Builder
		for _, chunk := range chunks {
			if utf8.RuneCountInString(chunk) > 13 || !strings.HasPrefix(chunk, open) || !strings.HasSuffix(chunk, close) {
				t.Fatalf("invalid chunk: %q", chunk)
			}
			fragment := strings.TrimSuffix(strings.TrimPrefix(chunk, open), close)
			if len(fragment) >= 3 && strings.Trim(fragment, "`") == "" {
				t.Fatalf("split created an accidental closing fence: %q", chunk)
			}
			got.WriteString(fragment)
		}
		if got.String() != body {
			t.Fatalf("changed code: %q instead of %q", got.String(), body)
		}
	}
}

func TestSplitMessageCodeFenceAwareNonPositiveLimit(t *testing.T) {
	const text = "```\nhello\n```"
	for _, limit := range []int{0, -1} {
		if got := SplitMessageCodeFenceAware(text, limit); len(got) != 1 || got[0] != text {
			t.Errorf("limit %d changed input: %q", limit, got)
		}
	}
}

func TestSplitMessageCodeFenceAwareWideFenceFallback(t *testing.T) {
	const text = "``````md\n中文内容\n``````"
	const limit = 14
	chunks := SplitMessageCodeFenceAware(text, limit)
	if strings.Join(chunks, "") != text {
		t.Fatalf("plain fallback changed the source: %q", chunks)
	}
	for _, s := range chunks {
		if utf8.RuneCountInString(s) > limit {
			t.Fatalf("oversized fallback: %q", s)
		}
	}
}
