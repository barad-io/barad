package tui

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// ---------------------------------------------------------------- goldmark AST & parsers

var (
	kindMathBlock  = ast.NewNodeKind("MathBlock")
	kindMathInline = ast.NewNodeKind("MathInline")
)

type mathBlockNode struct {
	ast.BaseBlock
	TeX string
}

func (n *mathBlockNode) Kind() ast.NodeKind { return kindMathBlock }
func (n *mathBlockNode) Dump(src []byte, level int) {
	ast.DumpHelper(n, src, level, map[string]string{"TeX": n.TeX}, nil)
}

type mathInlineNode struct {
	ast.BaseInline
	TeX     string
	Display bool
}

func (n *mathInlineNode) Kind() ast.NodeKind { return kindMathInline }
func (n *mathInlineNode) Dump(src []byte, level int) {
	ast.DumpHelper(n, src, level, map[string]string{"TeX": n.TeX}, nil)
}

type mathExtension struct{}

func (mathExtension) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(
		parser.WithBlockParsers(util.Prioritized(&mathBlockParser{}, 650)),
		parser.WithInlineParsers(util.Prioritized(&mathInlineParser{}, 150)),
	)
}

type mathBlockState struct {
	closer []byte
	lines  []string
}

var mathBlockInfoKey = parser.NewContextKey()

type mathBlockParser struct{}

func (p *mathBlockParser) Trigger() []byte { return []byte{'$', '\\'} }

func (p *mathBlockParser) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, _ := reader.PeekLine()
	indent := 0
	for indent < len(line) && indent < 3 && line[indent] == ' ' {
		indent++
	}
	rest := line[indent:]
	var closer []byte
	switch {
	case bytes.HasPrefix(rest, []byte("$$")):
		closer = []byte("$$")
	case bytes.HasPrefix(rest, []byte(`\[`)):
		closer = []byte(`\]`)
	default:
		return nil, parser.NoChildren
	}

	after := bytes.TrimRight(rest[2:], "\r\n")
	trimmed := bytes.TrimSpace(after)
	if bytes.HasSuffix(trimmed, closer) && len(trimmed) > len(closer) {
		idx := bytes.LastIndex(after, closer)
		content := strings.TrimSpace(string(after[:idx]))
		if content == "" {
			return nil, parser.NoChildren
		}
		reader.AdvanceToEOL()
		return &mathBlockNode{TeX: content}, parser.Close | parser.NoChildren
	}

	// Multi-line display block: verify a closing delimiter exists ahead before
	// committing so an unclosed `$$` falls back cleanly to normal paragraph text.
	savedLine, savedSeg := reader.Position()
	reader.AdvanceLine()
	found := false
	for {
		next, _ := reader.PeekLine()
		if len(next) == 0 {
			break
		}
		if bytes.HasSuffix(bytes.TrimSpace(next), closer) {
			found = true
			break
		}
		reader.AdvanceLine()
	}
	reader.SetPosition(savedLine, savedSeg)
	if !found {
		return nil, parser.NoChildren
	}

	st := &mathBlockState{closer: closer}
	if s := strings.TrimSpace(string(after)); s != "" {
		st.lines = append(st.lines, s)
	}
	pc.Set(mathBlockInfoKey, st)
	reader.AdvanceToEOL()
	return &mathBlockNode{}, parser.NoChildren
}

func (p *mathBlockParser) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	st, _ := pc.Get(mathBlockInfoKey).(*mathBlockState)
	if st == nil {
		return parser.Close
	}
	line, _ := reader.PeekLine()
	trimmed := bytes.TrimSpace(line)
	if bytes.HasSuffix(trimmed, st.closer) {
		raw := bytes.TrimRight(line, "\r\n")
		idx := bytes.LastIndex(raw, st.closer)
		if before := strings.TrimSpace(string(raw[:idx])); before != "" {
			st.lines = append(st.lines, before)
		}
		reader.AdvanceToEOL()
		return parser.Close
	}
	st.lines = append(st.lines, strings.TrimRight(string(line), "\r\n"))
	reader.AdvanceToEOL()
	return parser.Continue | parser.NoChildren
}

func (p *mathBlockParser) Close(node ast.Node, _ text.Reader, pc parser.Context) {
	if st, _ := pc.Get(mathBlockInfoKey).(*mathBlockState); st != nil {
		if mb, ok := node.(*mathBlockNode); ok && mb.TeX == "" {
			mb.TeX = strings.TrimSpace(strings.Join(st.lines, "\n"))
		}
		pc.Set(mathBlockInfoKey, nil)
	}
}

func (p *mathBlockParser) CanInterruptParagraph() bool { return true }
func (p *mathBlockParser) CanAcceptIndentedLine() bool { return false }

type mathInlineParser struct{}

func (p *mathInlineParser) Trigger() []byte { return []byte{'$', '\\'} }

func isMathSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isDigitByte(b byte) bool {
	return b >= '0' && b <= '9'
}

func (p *mathInlineParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, seg := block.PeekLine()
	if len(line) < 2 {
		return nil
	}

	// 1. LaTeX \( ... \) and \[ ... \]
	if line[0] == '\\' && (line[1] == '(' || line[1] == '[') {
		display := line[1] == '['
		closeChar := byte(')')
		if display {
			closeChar = ']'
		}
		closeIdx := -1
		for i := 2; i < len(line); i++ {
			if line[i] == '\\' && i+1 < len(line) {
				if line[i+1] == closeChar {
					closeIdx = i
					break
				}
				i++
			}
		}
		if closeIdx < 0 {
			return nil
		}
		content := strings.TrimSpace(string(line[2:closeIdx]))
		if content == "" {
			return nil
		}
		block.Advance(closeIdx + 2)
		return &mathInlineNode{TeX: content, Display: display}
	}

	if line[0] != '$' {
		return nil
	}
	// Avoid matching trailing currency like `100$`.
	if seg.Start > 0 {
		src := block.Source()
		if prev := src[seg.Start-1]; isDigitByte(prev) || prev == '\\' {
			return nil
		}
	}

	// 2. Inline $$ ... $$
	if line[1] == '$' {
		closeIdx := -1
		for i := 2; i+1 < len(line); i++ {
			if line[i] == '\\' {
				i++
				continue
			}
			if line[i] == '$' && line[i+1] == '$' {
				closeIdx = i
				break
			}
		}
		if closeIdx < 0 {
			return nil
		}
		content := strings.TrimSpace(string(line[2:closeIdx]))
		if content == "" {
			return nil
		}
		block.Advance(closeIdx + 2)
		return &mathInlineNode{TeX: content, Display: true}
	}

	// 3. Inline $ ... $ with strict currency-safe boundaries.
	if isMathSpaceByte(line[1]) {
		return nil
	}
	closeIdx := -1
	hasTeXCmd := false
	for i := 1; i < len(line); i++ {
		if line[i] == '`' {
			return nil
		}
		if line[i] == '\\' && i+1 < len(line) {
			hasTeXCmd = true
			i++
			continue
		}
		if line[i] == '$' {
			prev := line[i-1]
			var next byte
			if i+1 < len(line) {
				next = line[i+1]
			}
			if !isMathSpaceByte(prev) && next != '$' && !isDigitByte(next) {
				closeIdx = i
				break
			}
			// Allow an unescaped currency `$400` only inside an explicit TeX
			// formula so prose like `$400, where $x > 0$` never swallows `$x > 0$`.
			if !(hasTeXCmd && isDigitByte(next)) {
				return nil
			}
		}
	}
	if closeIdx < 0 {
		return nil
	}
	content := strings.TrimSpace(string(line[1:closeIdx]))
	if content == "" {
		return nil
	}
	block.Advance(closeIdx + 1)
	return &mathInlineNode{TeX: content}
}

// ---------------------------------------------------------------- TeX -> Unicode formatter

var texSymbols = map[string]string{
	// Relations & logic
	"ge": "≥", "geq": "≥", "geqslant": "≥",
	"le": "≤", "leq": "≤", "leqslant": "≤",
	"ne": "≠", "neq": "≠",
	"approx": "≈", "equiv": "≡", "sim": "∼", "simeq": "≃", "cong": "≅", "propto": "∝",
	"ll": "≪", "gg": "≫",
	"in": "∈", "notin": "∉", "ni": "∋",
	"subset": "⊂", "subseteq": "⊆", "supset": "⊃", "supseteq": "⊇",
	"forall": "∀", "exists": "∃", "emptyset": "∅", "varnothing": "∅",
	// Operators
	"times": "×", "cdot": "·", "cdots": "⋯", "ldots": "…", "dots": "…",
	"pm": "±", "mp": "∓", "div": "÷", "ast": "∗", "star": "⋆", "circ": "∘",
	"cup": "∪", "cap": "∩", "land": "∧", "wedge": "∧", "lor": "∨", "vee": "∨",
	"neg": "¬", "lnot": "¬", "oplus": "⊕", "otimes": "⊗",
	"infty": "∞", "partial": "∂", "nabla": "∇", "sum": "∑", "prod": "∏", "int": "∫",
	"degree": "°", "angle": "∠", "perp": "⊥", "parallel": "∥",
	// Arrows
	"to": "→", "rightarrow": "→", "longrightarrow": "→",
	"leftarrow": "←", "gets": "←", "longleftarrow": "←",
	"leftrightarrow": "↔", "Rightarrow": "⇒", "implies": "⇒",
	"Leftarrow": "⇐", "Leftrightarrow": "⇔", "iff": "⇔", "mapsto": "↦",
	// Greek lowercase & uppercase
	"alpha": "α", "beta": "β", "gamma": "γ", "delta": "δ",
	"epsilon": "ε", "varepsilon": "ε", "zeta": "ζ", "eta": "η",
	"theta": "θ", "vartheta": "ϑ", "iota": "ι", "kappa": "κ",
	"lambda": "λ", "mu": "μ", "nu": "ν", "xi": "ξ",
	"pi": "π", "varpi": "ϖ", "rho": "ρ", "varrho": "ϱ",
	"sigma": "σ", "varsigma": "ς", "tau": "τ", "upsilon": "υ",
	"phi": "φ", "varphi": "φ", "chi": "χ", "psi": "ψ", "omega": "ω",
	"Gamma": "Γ", "Delta": "Δ", "Theta": "Θ", "Lambda": "Λ",
	"Xi": "Ξ", "Pi": "Π", "Sigma": "Σ", "Upsilon": "Υ",
	"Phi": "Φ", "Psi": "Ψ", "Omega": "Ω",
	// Named functions
	"max": "max", "min": "min", "arg": "arg", "argmax": "argmax", "argmin": "argmin",
	"sup": "sup", "inf": "inf", "lim": "lim", "log": "log", "ln": "ln", "exp": "exp",
	"sin": "sin", "cos": "cos", "tan": "tan", "cot": "cot", "sec": "sec", "csc": "csc",
	"det": "det", "dim": "dim", "gcd": "gcd", "Pr": "Pr", "mod": "mod", "bmod": "mod", "pmod": "mod",
	// Brackets & spacing
	"langle": "⟨", "rangle": "⟩", "lceil": "⌈", "rceil": "⌉", "lfloor": "⌊", "rfloor": "⌋",
	"quad": " ", "qquad": "  ", "enspace": " ", "thinspace": " ",
}

var texDropCommands = map[string]bool{
	"left": true, "right": true, "big": true, "Big": true, "bigg": true, "Bigg": true,
	"bigl": true, "bigr": true, "Bigl": true, "Bigr": true,
	"displaystyle": true, "textstyle": true, "scriptstyle": true, "limits": true, "nolimits": true,
}

var texTextWrappers = map[string]bool{
	"text": true, "textrm": true, "textbf": true, "textit": true, "texttt": true,
	"mathrm": true, "mathbf": true, "mathit": true, "mathsf": true, "mathtt": true,
	"mathcal": true, "mathbb": true, "mathfrak": true, "operatorname": true, "boxed": true,
}

var subMap = map[rune]rune{
	'0': '₀', '1': '₁', '2': '₂', '3': '₃', '4': '₄',
	'5': '₅', '6': '₆', '7': '₇', '8': '₈', '9': '₉',
	'+': '₊', '-': '₋', '=': '₌', '(': '₍', ')': '₎',
	'a': 'ₐ', 'e': 'ₑ', 'h': 'ₕ', 'i': 'ᵢ', 'j': 'ⱼ',
	'k': 'ₖ', 'l': 'ₗ', 'm': 'ₘ', 'n': 'ₙ', 'o': 'ₒ',
	'p': 'ₚ', 'r': 'ᵣ', 's': 'ₛ', 't': 'ₜ', 'u': 'ᵤ',
	'v': 'ᵥ', 'x': 'ₓ',
}

var supMap = map[rune]rune{
	'0': '⁰', '1': '¹', '2': '²', '3': '³', '4': '⁴',
	'5': '⁵', '6': '⁶', '7': '⁷', '8': '⁸', '9': '⁹',
	'+': '⁺', '-': '⁻', '=': '⁼', '(': '⁽', ')': '⁾',
	'n': 'ⁿ', 'i': 'ⁱ',
}

// formatTeXUnicode converts LaTeX math expressions into clean, readable
// Unicode suitable for terminal rendering.
func formatTeXUnicode(src string) string {
	out := renderTeX(src, false)
	// Clean spacing around punctuation while preserving line breaks.
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		l = strings.Join(strings.Fields(l), " ")
		l = strings.ReplaceAll(l, "( ", "(")
		l = strings.ReplaceAll(l, " )", ")")
		l = strings.ReplaceAll(l, " ,", ",")
		l = strings.ReplaceAll(l, ",;", ", ")
		l = strings.Join(strings.Fields(l), " ")
		lines[i] = l
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func renderTeX(s string, literalText bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		ch := s[i]
		if ch == '\\' {
			if i+1 >= len(s) {
				i++
				continue
			}
			next := s[i+1]
			// Single-character escapes & spacing commands.
			if !isASCIILetter(next) {
				i += 2
				switch next {
				case '$', '%', '_', '{', '}', '&', '#', '^', '~':
					b.WriteByte(next)
				case '|':
					b.WriteString("‖")
				case ',', ';', ':', ' ':
					b.WriteByte(' ')
				case '!':
					// negative thin space -> omit
				case '\\':
					b.WriteByte('\n')
				default:
					b.WriteByte(next)
				}
				continue
			}
			// Control word \name
			start := i + 1
			j := start
			for j < len(s) && isASCIILetter(s[j]) {
				j++
			}
			cmd := s[start:j]
			i = j
			if i < len(s) && s[i] == '*' {
				i++
			}

			if texDropCommands[cmd] {
				continue
			}
			if texTextWrappers[cmd] {
				arg, nextI := readTeXGroup(s, i)
				i = nextI
				b.WriteString(renderTeX(arg, true))
				continue
			}
			if cmd == "frac" || cmd == "dfrac" || cmd == "tfrac" {
				num, nextI := readTeXGroup(s, i)
				den, nextI2 := readTeXGroup(s, nextI)
				i = nextI2
				numS := strings.TrimSpace(renderTeX(num, false))
				denS := strings.TrimSpace(renderTeX(den, false))
				if needsFracParens(numS) {
					numS = "(" + numS + ")"
				}
				if needsFracParens(denS) {
					denS = "(" + denS + ")"
				}
				if strings.ContainsAny(numS+denS, " +-") {
					b.WriteString(numS + " / " + denS)
				} else {
					b.WriteString(numS + "/" + denS)
				}
				continue
			}
			if cmd == "sqrt" {
				root := ""
				k := skipSpaces(s, i)
				if k < len(s) && s[k] == '[' {
					if end := strings.IndexByte(s[k+1:], ']'); end >= 0 {
						root = strings.TrimSpace(renderTeX(s[k+1:k+1+end], false))
						i = k + 1 + end + 1
					}
				}
				arg, nextI := readTeXGroup(s, i)
				i = nextI
				inner := strings.TrimSpace(renderTeX(arg, false))
				if root != "" {
					b.WriteString(formatScript(root, supMap, "^"))
				}
				if utf8.RuneCountInString(inner) <= 1 {
					b.WriteString("√" + inner)
				} else {
					b.WriteString("√(" + inner + ")")
				}
				continue
			}
			if cmd == "begin" || cmd == "end" {
				_, nextI := readTeXGroup(s, i)
				i = nextI
				continue
			}
			if sym, ok := texSymbols[cmd]; ok {
				b.WriteString(sym)
				// Add a space after word-like functions when followed by a letter/digit
				// (e.g., `\log x` -> `log x`, while `\max(a, b)` stays `max(a, b)`).
				if isWordSymbol(sym) && i < len(s) && (isASCIILetter(s[i]) || isDigitByte(s[i])) {
					b.WriteByte(' ')
				}
				continue
			}
			// Unknown command: preserve readable name without leading backslash.
			b.WriteString(cmd)
			continue
		}

		if !literalText && (ch == '_' || ch == '^') {
			arg, nextI := readTeXGroup(s, i+1)
			i = nextI
			rendered := strings.TrimSpace(renderTeX(arg, false))
			if ch == '^' && rendered == "∘" {
				b.WriteString("°")
				continue
			}
			if ch == '_' {
				b.WriteString(formatScript(rendered, subMap, "_"))
			} else {
				b.WriteString(formatScript(rendered, supMap, "^"))
			}
			continue
		}

		if !literalText && (ch == '{' || ch == '}') {
			i++
			continue
		}

		if !literalText && ch == '~' {
			b.WriteByte(' ')
			i++
			continue
		}

		if !literalText && ch == '&' {
			b.WriteString("  ")
			i++
			continue
		}

		r, sz := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += sz
	}
	return b.String()
}

func formatScript(text string, table map[rune]rune, fallbackPrefix string) string {
	if text == "" {
		return ""
	}
	runes := []rune(text)
	allMapped := true
	mappedDigitsPrefix := 0
	for idx, r := range runes {
		if _, ok := table[r]; !ok {
			allMapped = false
		} else if idx == mappedDigitsPrefix && unicode.IsDigit(r) {
			mappedDigitsPrefix++
		}
	}
	if allMapped {
		var b strings.Builder
		for _, r := range runes {
			b.WriteRune(table[r])
		}
		return b.String()
	}
	// Digits + short unit suffix like `14d` -> `₁₄d`.
	if mappedDigitsPrefix > 0 && len(runes)-mappedDigitsPrefix <= 2 {
		suffixLetters := true
		for _, r := range runes[mappedDigitsPrefix:] {
			if !unicode.IsLetter(r) {
				suffixLetters = false
				break
			}
		}
		if suffixLetters {
			var b strings.Builder
			for _, r := range runes[:mappedDigitsPrefix] {
				b.WriteRune(table[r])
			}
			for _, r := range runes[mappedDigitsPrefix:] {
				b.WriteRune(r)
			}
			return b.String()
		}
	}
	if strings.ContainsAny(text, " +-*/=<>(),") {
		return fallbackPrefix + "(" + text + ")"
	}
	return fallbackPrefix + text
}

func readTeXGroup(s string, i int) (string, int) {
	i = skipSpaces(s, i)
	if i >= len(s) {
		return "", i
	}
	if s[i] == '{' {
		depth := 0
		start := i + 1
		for j := i; j < len(s); j++ {
			if s[j] == '\\' && j+1 < len(s) {
				j++
				continue
			}
			if s[j] == '{' {
				depth++
			} else if s[j] == '}' {
				depth--
				if depth == 0 {
					return s[start:j], j + 1
				}
			}
		}
		return s[start:], len(s)
	}
	if s[i] == '\\' && i+1 < len(s) {
		j := i + 1
		if isASCIILetter(s[j]) {
			for j < len(s) && isASCIILetter(s[j]) {
				j++
			}
			return s[i:j], j
		}
		return s[i : i+2], i + 2
	}
	_, sz := utf8.DecodeRuneInString(s[i:])
	return s[i : i+sz], i + sz
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isWordSymbol(sym string) bool {
	if len(sym) < 2 {
		return false
	}
	for i := 0; i < len(sym); i++ {
		if !isASCIILetter(sym[i]) {
			return false
		}
	}
	return true
}

func needsFracParens(s string) bool {
	depth := 0
	for _, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '+', '-', ' ':
			if depth == 0 {
				return true
			}
		}
	}
	return false
}
