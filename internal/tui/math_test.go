package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func renderMarkdownPlain(src string, width int) string {
	lines := Markdown(src, width)
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = ansi.Strip(l.Paint(nil, 0))
	}
	return strings.Join(out, "\n")
}

func TestMarkdownMathInlineAndDisplayCLI(t *testing.T) {
	// Exact user Antigravity example (properly escaped TeX)
	sample := `Pause (Costlier): $\text{effSpend}_{14\text{d}} \ge \max(2 \times \text{BenchCost},\; \$400)$ and $P(\text{true CPP} > \text{BenchCost}) \ge 85\%$ (or 90%).`
	got := renderMarkdownPlain(sample, 200)
	want := "Pause (Costlier): effSpend₁₄d ≥ max(2 × BenchCost, $400) and P(true CPP > BenchCost) ≥ 85% (or 90%)."
	if got != want {
		t.Fatalf("inline math:\n got: %q\nwant: %q", got, want)
	}

	// Sloppy unescaped `$400` and `85%` inside math spans
	sloppy := `Pause (Costlier): $\text{effSpend}_{14\text{d}} \ge \max(2 \times \text{BenchCost},; $400)$ and $P(\text{true CPP} > \text{BenchCost}) \ge 85%$ (or 90%).`
	gotSloppy := renderMarkdownPlain(sloppy, 200)
	if gotSloppy != want {
		t.Fatalf("sloppy inline math:\n got: %q\nwant: %q", gotSloppy, want)
	}

	// Display blocks ($$...$$ and \[...\]) + inline \(...\) + fractions/roots/Greek
	mixed := "$$\n\\frac{a + b}{c} = \\sqrt{x^2 + y^2}\n$$\n\nInline \\(\\alpha + \\beta \\to \\infty\\) and:\n\n\\[\n\\sum_{i=1}^{n} x_i\n\\]"
	gotMixed := renderMarkdownPlain(mixed, 120)
	for _, sub := range []string{"▏ (a + b) / c = √(x² + y²)", "Inline α + β → ∞ and:", "▏ ∑ᵢ₌₁ⁿ xᵢ"} {
		if !strings.Contains(gotMixed, sub) {
			t.Fatalf("missing %q in:\n%s", sub, gotMixed)
		}
	}
}

func TestMarkdownMathCurrencyAndCodeSafetyCLI(t *testing.T) {
	prose := "Budget is between $400 and $600 (or $50-$100), and code `$x + y$` stays literal."
	got := renderMarkdownPlain(prose, 200)
	if got != prose {
		t.Fatalf("currency/code altered:\n got: %q\nwant: %q", got, prose)
	}

	mixed := `Budget is $400, where $x \ge 0$.`
	gotMixed := renderMarkdownPlain(mixed, 200)
	wantMixed := "Budget is $400, where x ≥ 0."
	if gotMixed != wantMixed {
		t.Fatalf("mixed currency + math:\n got: %q\nwant: %q", gotMixed, wantMixed)
	}
}
