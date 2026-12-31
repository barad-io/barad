package tui

import (
	"fmt"
	"image/color"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Seg is a run of text in one style. PreStyled is set only by trusted internal
// renderers (such as pre-painted markdown table cells) whose contents have
// already been sanitized.
type Seg struct {
	Text      string
	Style     lipgloss.Style
	PreStyled bool
}

// Line is one row of segments.
type Line []Seg

func S(text string, style lipgloss.Style) Seg { return Seg{Text: text, Style: style} }

// PS wraps text already painted by a trusted internal renderer.
func PS(text string) Seg { return Seg{Text: text, PreStyled: true} }

var utf8C1Replacer = strings.NewReplacer(
	"\u009b", "\x1b[", // CSI
	"\u009d", "\x1b]", // OSC
	"\u0090", "\x1bP", // DCS
	"\u0098", "\x1bX", // SOS
	"\u009e", "\x1b^", // PM
	"\u009f", "\x1b_", // APC
	"\u009c", "\x1b\\", // ST
)

// SanitizeTerminalText strips ANSI/OSC/DCS escape sequences and C0/C1 control
// characters (preserving \n and \t) so untrusted remote text can never inject
// terminal control sequences (OSC 52 clipboard writes, OSC 8 spoofed links,
// cursor motion, or CR line overwrites) into the user's host terminal.
func SanitizeTerminalText(s string) string {
	if s == "" {
		return ""
	}
	hasEsc := false
	hasUTF8C1 := false
	clean := true
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b == 0x1b {
				hasEsc = true
				clean = false
			} else if b == '\r' || (b < 0x20 && b != '\n' && b != '\t') || b == 0x7f {
				clean = false
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && sz == 1 {
			if b >= 0x80 && b <= 0x9f {
				hasEsc = true
				clean = false
			}
		} else if r >= 0x80 && r <= 0x9f {
			hasUTF8C1 = true
			hasEsc = true
			clean = false
		}
		i += sz
	}
	if clean {
		return s
	}
	if hasUTF8C1 {
		s = utf8C1Replacer.Replace(s)
	}
	if hasEsc {
		s = ansi.Strip(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\r' || (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s Seg) safeText() string {
	if s.PreStyled {
		return s.Text
	}
	return SanitizeTerminalText(s.Text)
}

func (l Line) Width() int {
	w := 0
	for _, s := range l {
		w += ansi.StringWidth(s.safeText())
	}
	return w
}

// Paint renders a line on bg (nil keeps the terminal's native background),
// padded or cut to width when width > 0.
func (l Line) Paint(bg color.Color, width int) string {
	var b strings.Builder
	used := 0
	for _, s := range l {
		text := s.safeText()
		if width > 0 {
			room := width - used
			if room <= 0 {
				break
			}
			if ansi.StringWidth(text) > room {
				text = ansi.Truncate(text, room, "")
			}
		}
		used += ansi.StringWidth(text)
		if s.PreStyled {
			b.WriteString(text)
			continue
		}
		st := s.Style
		if _, none := st.GetBackground().(lipgloss.NoColor); none && bg != nil {
			st = st.Background(bg)
		}
		b.WriteString(st.Render(text))
	}
	if width > used {
		pad := lipgloss.NewStyle()
		if bg != nil {
			pad = pad.Background(bg)
		}
		b.WriteString(pad.Render(strings.Repeat(" ", width-used)))
	}
	return b.String()
}

// Wrap word-wraps segments to width, preserving each word's style and keeping
// adjacent non-space segments (such as inline code backticks and punctuation)
// together as indivisible words.
func Wrap(segs []Seg, width int) []Line {
	width = max(width, 1)
	var lines []Line
	var cur Line
	curW := 0
	flush := func() {
		lines = append(lines, cur)
		cur, curW = nil, 0
	}
	wrapFlush := func() {
		for len(cur) > 0 && cur[len(cur)-1].Text == " " {
			cur = cur[:len(cur)-1]
		}
		flush()
	}

	var word []Seg
	wordW := 0
	emitWord := func() {
		if len(word) == 0 {
			return
		}
		if curW+wordW <= width {
			cur = append(cur, word...)
			curW += wordW
			word, wordW = nil, 0
			return
		}
		if curW > 0 {
			wrapFlush()
		}
		if wordW <= width {
			cur = append(cur, word...)
			curW = wordW
			word, wordW = nil, 0
			return
		}
		for _, ws := range word {
			txt := ws.Text
			for txt != "" {
				room := width - curW
				if room <= 0 {
					flush()
					room = width
				}
				if tw := ansi.StringWidth(txt); tw <= room {
					cur = append(cur, Seg{Text: txt, Style: ws.Style, PreStyled: ws.PreStyled})
					curW += tw
					break
				}
				head := ansi.Truncate(txt, room, "")
				if head == "" {
					if curW > 0 {
						flush()
						continue
					}
					_, sz := utf8.DecodeRuneInString(txt)
					head = txt[:sz]
				}
				cur = append(cur, Seg{Text: head, Style: ws.Style, PreStyled: ws.PreStyled})
				curW += ansi.StringWidth(head)
				txt = txt[len(head):]
				if txt != "" {
					flush()
				}
			}
		}
		word, wordW = nil, 0
	}

	for _, s := range segs {
		for pi, part := range strings.Split(s.safeText(), "\n") {
			if pi > 0 {
				emitWord()
				flush()
			}
			for _, tok := range splitKeepSpaces(part) {
				if tok == " " {
					emitWord()
					if curW == 0 {
						continue
					}
					if curW+1 > width {
						wrapFlush()
						continue
					}
					cur = append(cur, Seg{Text: " ", Style: s.Style})
					curW++
					continue
				}
				word = append(word, Seg{Text: tok, Style: s.Style, PreStyled: s.PreStyled})
				wordW += ansi.StringWidth(tok)
			}
		}
	}
	emitWord()
	if len(cur) > 0 || len(lines) == 0 {
		flush()
	}
	return lines
}

func splitKeepSpaces(s string) []string {
	var out []string
	start := 0
	for i, r := range s {
		if r == ' ' {
			if i > start {
				out = append(out, s[start:i])
			}
			out = append(out, " ")
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// PadRight pads s to w cells, or truncates it with an ellipsis.
func PadRight(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if d := w - ansi.StringWidth(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return ansi.Truncate(s, w, "…")
}

// ruled prefixes lines with a thin vertical accent bar.
func ruled(lines []Line, c color.Color) []Line {
	out := make([]Line, len(lines))
	for i, l := range lines {
		out[i] = append(Line{S("▏ ", Fg(c))}, l...)
	}
	return out
}

func gap(n int) Seg { return S(strings.Repeat(" ", max(0, n)), lipgloss.NewStyle()) }

// spread puts right at the far end of a line w cells wide.
func spread(left, right Line, w int) Line {
	g := w - left.Width() - right.Width()
	if g < 1 {
		g = 1
	}
	return append(append(left, gap(g)), right...)
}

// highlightLine returns a full-width copy of l with bg painted across every
// segment (including gaps and trailing padding up to w) so a selected row
// connects left and right columns visually across wide terminals.
func highlightLine(l Line, bg color.Color, w int) Line {
	out := make(Line, 0, len(l)+1)
	used := 0
	for _, seg := range l {
		txt := seg.safeText()
		st := seg.Style
		if _, none := st.GetBackground().(lipgloss.NoColor); none && bg != nil {
			st = st.Background(bg)
		}
		out = append(out, Seg{Text: txt, Style: st, PreStyled: seg.PreStyled})
		used += ansi.StringWidth(txt)
	}
	if w > used {
		st := lipgloss.NewStyle()
		if bg != nil {
			st = st.Background(bg)
		}
		out = append(out, Seg{Text: strings.Repeat(" ", w-used), Style: st})
	}
	return out
}

// linked attaches an OSC 8 hyperlink when address is a safe web or mailto URL.
func linked(st lipgloss.Style, address string) lipgloss.Style {
	if !openable(address) {
		return st
	}
	return st.Hyperlink(address)
}

func openable(address string) bool {
	if address == "" || !utf8.ValidString(address) {
		return false
	}
	for _, r := range address {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "https", "http":
		return u.Host != ""
	case "mailto":
		return u.Opaque != ""
	default:
		return false
	}
}

var bareURL = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `]+[^\s<>"'.,;:!?)\]}` + "`" + `]`)

// linkify converts bare URLs in plain text into OSC 8 hyperlinks.
func linkify(text string, st lipgloss.Style) []Seg {
	var out []Seg
	last := 0
	for _, m := range bareURL.FindAllStringIndex(text, -1) {
		out = append(out, S(text[last:m[0]], st), S(text[m[0]:m[1]], linked(st.Underline(true), text[m[0]:m[1]])))
		last = m[1]
	}
	return append(out, S(text[last:], st))
}

// OpenURL hands a safe URL to the system's browser. Tests replace it.
var OpenURL = func(address string) error {
	if !openable(address) {
		return fmt.Errorf("refusing to open unsupported URL %q", address)
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", address).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", address).Start()
	}
	return exec.Command("xdg-open", address).Start()
}
