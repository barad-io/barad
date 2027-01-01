package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// overlay is any alt-screen modal (session picker, transcript pager, or panel).
// Modals live on app.modals as a simple stack and derive their view rows
// directly from live app state.
type overlay interface {
	Update(a *app, msg tea.Msg) tea.Cmd
	View(a *app, w, h int) []string
	Animating(a *app) bool
}

// remote tracks a cached asynchronous fetch on app.
type remote[T any] struct {
	data    T
	loaded  bool
	loading bool
	err     string
}

func (r *remote[T]) start() bool {
	if r.loading {
		return false
	}
	r.loading = true
	r.err = ""
	return true
}

func (r *remote[T]) finish(data T, err error) {
	r.loading = false
	if err != nil {
		r.err = err.Error()
		return
	}
	r.data = data
	r.loaded = true
	r.err = ""
}

func remoteGet[K comparable, T any](m map[K]*remote[T], k K) *remote[T] {
	r := m[k]
	if r == nil {
		r = &remote[T]{}
		m[k] = r
	}
	return r
}

// ---------------------------------------------------------------- dumb modal helpers

type modalRow struct {
	label  string
	value  string
	danger bool
	accent bool
}

type listNav struct {
	sel int
}

func (n *listNav) clamp(count int) {
	if count <= 0 {
		n.sel = 0
		return
	}
	if n.sel >= count {
		n.sel = count - 1
	}
	if n.sel < 0 {
		n.sel = 0
	}
}

func (n *listNav) key(ks string, count int) bool {
	n.clamp(count)
	switch ks {
	case "up", "k":
		if n.sel > 0 {
			n.sel--
		}
		return true
	case "down", "j":
		if n.sel < count-1 {
			n.sel++
		}
		return true
	}
	return false
}

func (n *listNav) render(rows []modalRow, w, maxH int) []Line {
	n.clamp(len(rows))
	listH := max(3, maxH)
	start := 0
	if n.sel >= listH {
		start = n.sel - listH + 1
	}
	end := min(len(rows), start+listH)
	out := make([]Line, 0, end-start)
	for i := start; i < end; i++ {
		it := rows[i]
		pref := "  "
		st := SSec
		if it.danger {
			st = SDanger
		} else if it.accent {
			st = SAccent
		}
		if i == n.sel {
			pref = "▸ "
			st = st.Bold(true)
			if !it.danger && !it.accent {
				st = SText.Bold(true)
			}
		}
		label := singleLinePaste(it.label)
		if val := singleLinePaste(it.value); val != "" {
			maxLabelW := max(12, w-12)
			left := Line{S(pref, SAccent), S(ansi.Truncate(label, maxLabelW, "…"), st)}
			valW := max(8, w-left.Width()-3)
			right := Line{S(ansi.Truncate(val, valW, "…"), SFaint)}
			out = append(out, spread(left, right, w))
		} else {
			out = append(out, Line{S(pref, SAccent), S(ansi.Truncate(label, max(10, w-2), "…"), st)})
		}
	}
	return out
}

type textPrompt struct {
	label     string
	ed        Editor
	secret    bool
	multiline bool
	onSubmit  func(a *app, value string) tea.Cmd
}

type confirmDialog struct {
	question  string
	onConfirm func(a *app) tea.Cmd
}

type textViewer struct {
	title  string
	lines  []Line
	scroll int
}

// promptState owns optional modal sub-prompts (inline text input, yes/no
// confirmation, or scrollable text preview).
type promptState struct {
	input   *textPrompt
	confirm *confirmDialog
	viewer  *textViewer
}

func (p *promptState) active() bool {
	return p != nil && (p.viewer != nil || p.confirm != nil || p.input != nil)
}

func (p *promptState) title(fallback string) string {
	if p != nil && p.viewer != nil {
		return p.viewer.title
	}
	return fallback
}

func (p *promptState) openInput(label, initial string, secret, multiline bool, onSubmit func(*app, string) tea.Cmd) {
	ed := Editor{SingleLine: !multiline}
	if initial != "" {
		ed.Insert(initial)
	}
	p.input = &textPrompt{label: label, ed: ed, secret: secret, multiline: multiline, onSubmit: onSubmit}
}

func (p *promptState) openConfirm(question string, onConfirm func(*app) tea.Cmd) {
	p.confirm = &confirmDialog{question: question, onConfirm: onConfirm}
}

func (p *promptState) openViewer(title string, lines []Line) {
	p.viewer = &textViewer{title: title, lines: lines}
}

func (p *promptState) update(a *app, msg tea.Msg, busy bool) (tea.Cmd, bool) {
	if !p.active() {
		return nil, false
	}
	if pm, ok := msg.(tea.PasteMsg); ok {
		if p.input != nil && !busy {
			p.input.ed.SingleLine = !p.input.multiline
			p.input.ed.Insert(pm.Content)
		}
		return nil, true
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	ks := k.String()
	if p.viewer != nil {
		switch ks {
		case "esc", "q", "enter":
			p.viewer = nil
		case "up", "k":
			if p.viewer.scroll > 0 {
				p.viewer.scroll--
			}
		case "down", "j":
			if p.viewer.scroll < max(0, len(p.viewer.lines)-6) {
				p.viewer.scroll++
			}
		case "pgup":
			p.viewer.scroll = max(0, p.viewer.scroll-10)
		case "pgdown", "pgdn":
			p.viewer.scroll = min(max(0, len(p.viewer.lines)-6), p.viewer.scroll+10)
		}
		return nil, true
	}
	if p.confirm != nil {
		switch ks {
		case "y", "Y", "enter":
			if busy {
				return nil, true
			}
			fn := p.confirm.onConfirm
			p.confirm = nil
			return fn(a), true
		case "n", "N", "esc":
			p.confirm = nil
		}
		return nil, true
	}
	if p.input != nil {
		p.input.ed.SingleLine = !p.input.multiline
		switch ks {
		case "esc":
			p.input = nil
		case "enter":
			if busy {
				return nil, true
			}
			val := strings.TrimSpace(p.input.ed.Value())
			fn := p.input.onSubmit
			p.input = nil
			return fn(a, val), true
		default:
			if !busy {
				p.input.ed.Key(k, max(16, a.w-6))
			}
		}
		return nil, true
	}
	return nil, false
}

func (p *promptState) view(w, maxH int) []Line {
	if p.viewer != nil {
		vis := max(4, maxH-1)
		start := min(p.viewer.scroll, max(0, len(p.viewer.lines)-1))
		end := min(len(p.viewer.lines), start+vis)
		out := append([]Line{}, p.viewer.lines[start:end]...)
		foot := fmt.Sprintf("Lines %d–%d of %d · ↑/↓ scroll · Esc back", start+1, end, len(p.viewer.lines))
		out = append(out, Line{S(foot, SFaint)})
		return out
	}
	if p.confirm != nil {
		q := ansi.Truncate(singleLinePaste(p.confirm.question), max(12, w-3), "…")
		return []Line{
			{S("⚠ ", SWarn.Bold(true)), S(q, SText.Bold(true))},
			{S("  Press y/Enter to confirm, or n/Esc to cancel", SMuted)},
		}
	}
	if p.input != nil {
		var ed []Line
		if p.input.secret {
			stars := strings.Repeat("•", len(p.input.ed.Text))
			ed = []Line{{S(stars, SText), S(" ", SCursor)}}
		} else {
			maxLines := 1
			if p.input.multiline {
				maxLines = min(6, max(1, maxH-3))
			}
			ed = p.input.ed.Lines(max(12, w-4), maxLines, SText, "", true)
		}
		lines := make([]Line, 0, len(ed)+2)
		lines = append(lines, Line{S(singleLinePaste(p.input.label), SMuted)})
		for i, l := range ed {
			pref := "  "
			if i == 0 {
				pref = "❯ "
			}
			lines = append(lines, append(Line{S(pref, SAccent)}, l...))
		}
		hint := "  Enter save · Esc cancel"
		if p.input.multiline {
			hint = "  Enter save · Shift+Enter newline · Esc cancel"
		}
		lines = append(lines, Line{S(hint, SFaint)})
		return lines
	}
	return nil
}

// modalFrame wraps body lines in the standard divider header and pinned status footer.
func modalFrame(a *app, title string, body []Line, w, h int) []string {
	w = max(w, 28)
	h = max(h, 10)
	t := ansi.Truncate(singleLinePaste(title), max(8, w-4), "…")
	head := Line{S("── ", Fg(BorderDefault)), S(t, SAccent.Bold(true)), S(" ", Fg(BorderDefault))}
	if rem := w - head.Width(); rem > 0 {
		head = append(head, S(strings.Repeat("─", rem), Fg(BorderDefault)))
	}
	out := make([]string, 0, h)
	out = append(out, head.Paint(nil, 0))
	for _, bl := range body {
		if len(out) >= h-1 {
			break
		}
		out = append(out, bl.Paint(nil, 0))
	}
	for len(out) < h-1 {
		out = append(out, "")
	}
	out = append(out, a.renderFooter(w).Paint(nil, 0))
	return out
}

// renderModal renders a standard list/prompt modal inside modalFrame.
func renderModal(a *app, title string, header []Line, status string, rows []modalRow, nav *listNav, pr *promptState, hint string, w, h int) []string {
	w = max(w, 28)
	h = max(h, 10)
	bodyMaxH := max(6, h-3)
	if pr.active() {
		return modalFrame(a, pr.title(title), pr.view(w, bodyMaxH), w, h)
	}
	var body []Line
	body = append(body, header...)
	if status != "" {
		body = append(body, Line{S("  "+Spinner[a.frame%len(Spinner)]+" "+singleLinePaste(status), SMuted)})
	}
	if len(rows) == 0 {
		if len(header) == 0 && status == "" {
			body = append(body, Line{S("  (empty)", SFaint)})
		}
	} else {
		listH := max(3, bodyMaxH-len(body)-1)
		body = append(body, nav.render(rows, w, listH)...)
	}
	if hint != "" {
		body = append(body, Line{S("  "+ansi.Truncate(singleLinePaste(hint), max(10, w-2), "…"), SFaint)})
	}
	return modalFrame(a, title, body, w, h)
}
