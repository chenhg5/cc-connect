package discord

import (
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.StatusFooterSender = (*Platform)(nil)

func TestAppendDiscordSubtextFooter(t *testing.T) {
	cases := []struct{ name, content, footer, want string }{
		{"single line", "Answer.\n\n", "opus · out 1.7k · ctx 4%", "Answer.\n-# opus · out 1.7k · ctx 4%"},
		{"multi line skips blanks", "Answer.", "⏱ 12s\n\n  ~/Bots  \n", "Answer.\n-# ⏱ 12s\n-# ~/Bots"},
		{"empty content", "", "ctx 4%", "-# ctx 4%"},
		{"empty footer", "Answer.\n", "", "Answer."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := appendDiscordSubtextFooter(c.content, c.footer); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
