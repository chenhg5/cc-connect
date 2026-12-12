package core

import (
	"strings"
	"testing"
)

func TestMarkdownToSlackMrkdwn_InlineLatexAndCurrencySafety(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "inline greek sets and subscripts",
			in:   `Loss $\mathcal{L}_{\text{total}}(\theta) \le \lambda \|\theta\|_2^2$ for $x_i \in \mathbb{R}^d$.`,
			want: "Loss `ℒ_total(θ) ≤ λ ‖θ‖₂²` for xᵢ ∈ ℝᵈ.",
		},
		{
			name: "inline paren math",
			in:   `Gradient \(\nabla_\theta J(\theta) \approx 0\) converges.`,
			want: "Gradient `∇_θ J(θ) ≈ 0` converges.",
		},
		{
			name: "star in math uses unicode asterisk so slack bold never collides",
			in:   `Optimal $\theta^*$ minimizes $f(\theta^*)$ with $\bar{\alpha}_t$ and $\mathbf{0}^\top$.`,
			want: "Optimal θ∗ minimizes f(θ∗) with α\u0304ₜ and 0ᵀ.",
		},
		{
			name: "currency amounts stay untouched",
			in:   `Budget is $0 cross-cloud, or $5 to $10, or $100–$200 per month.`,
			want: "Budget is $0 cross-cloud, or $5 to $10, or $100–$200 per month.",
		},
		{
			name: "code spans and fenced blocks stay untouched",
			in:   "Use `$HOME` and `$x_i$`:\n```bash\necho $PATH $$\n```",
			want: "Use `$HOME` and `$x_i$`:\n```bash\necho $PATH $$\n```",
		},
		{
			name: "fraction and sqrt fallback",
			in:   `Formula $\frac{a+b}{2} + \sqrt{x_1^2 + x_2^2}$`,
			want: "Formula (a+b)/2 + √(x₁² + x₂²)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MarkdownToSlackMrkdwn(tc.in)
			if got != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestExtractDisplayMath(t *testing.T) {
	in := strings.Join([]string{
		"First equation:",
		"$$",
		`\mathcal{L}(\theta) = \frac{1}{N}\sum_{i=1}^N \ell_i`,
		"$$",
		"Ignore code: `$$not_math$$` and:",
		"```tex",
		"$$also_code$$",
		"```",
		`Second: \[\nabla_\theta J = 0\]`,
		`\begin{align*}`,
		`a &= b + c`,
		`\end{align*}`,
	}, "\n")

	rewritten, blocks := ExtractDisplayMath(in)
	if len(blocks) != 3 {
		t.Fatalf("blocks = %d, want 3: %#v", len(blocks), blocks)
	}
	for _, want := range []string{
		"*(Eq. 1)* `\\mathcal{L}(\\theta) = \\frac{1}{N}\\sum_{i=1}^N \\ell_i`",
		"*(Eq. 2)* `\\nabla_\\theta J = 0`",
		"*(Eq. 3)*\n```tex\n\\begin{align*}",
		"`$$not_math$$`",
		"$$also_code$$",
	} {
		if !strings.Contains(rewritten, want) {
			t.Fatalf("rewritten missing %q:\n%s", want, rewritten)
		}
	}
	if !strings.Contains(blocks[0], `\frac{1}{N}`) || blocks[1] != `\nabla_\theta J = 0` || !strings.Contains(blocks[2], `\begin{align*}`) {
		t.Fatalf("unexpected extracted blocks: %#v", blocks)
	}
}
