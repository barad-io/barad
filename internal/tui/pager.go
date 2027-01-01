package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/prefs"
)

// transcriptPager is an on-demand full-height transcript reader entered via PgUp
// when attached to a session. It temporarily switches Bubble Tea v2 to the
// alternate screen (preserving primary scrollback and composer draft untouched)
// and exits cleanly back to the primary-buffer inline viewport on Esc, q, or
// pressing PgDn at the bottom.
type transcriptPager struct {
	scroll int

	// Cached rendered lines so scrolling stays instant.
	cacheLines   []string
	cacheVer     uint64
	cacheW       int
	cacheWork    prefs.Work
	cacheOlder   bool
	cacheLoading bool
	cacheFrame   int
	cacheTheme   string
}

func (p *transcriptPager) bodyHeight(termH int) int {
	return max(4, termH-2)
}

func (p *transcriptPager) lines(a *app) []string {
	if a.conv == nil {
		return nil
	}
	w := a.transcriptWidth()
	active := a.conv.session.CurrentTurnID != "" || a.conv.session.HasBackgroundTasks() || a.conv.loadingOlder
	if p.cacheLines != nil &&
		p.cacheVer == a.conv.ver &&
		p.cacheW == w &&
		p.cacheWork == a.prefs.Work &&
		p.cacheOlder == a.conv.hasOlder &&
		p.cacheLoading == a.conv.loadingOlder &&
		p.cacheTheme == activeTheme &&
		(!active || p.cacheFrame == a.frame) {
		return p.cacheLines
	}

	var out []string
	if a.conv.loadingOlder {
		out = append(out, Line{S("  "+Spinner[a.frame%len(Spinner)]+" Loading earlier history…", SMuted)}.Paint(nil, 0), "")
	} else if a.conv.hasOlder {
		out = append(out, Line{S("  ↑ Earlier history available — press PgUp or o to load", SFaint)}.Paint(nil, 0), "")
	}

	blks := a.conv.blocks()
	for i, b := range blks {
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, renderExchange(a.conv, b.ex, w, a.prefs.Work, a.frame, a.now, a.cancelRequestedOn)...)
	}
	if len(out) == 0 {
		out = []string{Line{S("  (no messages yet)", SFaint)}.Paint(nil, 0)}
	}

	p.cacheLines = out
	p.cacheVer = a.conv.ver
	p.cacheW = w
	p.cacheWork = a.prefs.Work
	p.cacheOlder = a.conv.hasOlder
	p.cacheLoading = a.conv.loadingOlder
	p.cacheFrame = a.frame
	p.cacheTheme = activeTheme
	return out
}

func (a *app) openTranscriptPager() tea.Cmd {
	if a.conv == nil {
		return nil
	}
	p := &transcriptPager{}
	lines := p.lines(a)
	bodyH := p.bodyHeight(a.h)
	maxScroll := max(0, len(lines)-bodyH)
	// Start scrolled one page up from the bottom so PgUp feels immediate.
	pageStep := max(1, bodyH-2)
	if maxScroll > 0 {
		p.scroll = max(0, maxScroll-pageStep)
	} else {
		p.scroll = 0
	}
	a.transcript = p
	if maxScroll == 0 && a.conv.hasOlder && !a.conv.loadingOlder {
		return a.loadOlder()
	}
	return nil
}

func (a *app) exitTranscriptPager() tea.Cmd {
	if a.transcript == nil {
		return nil
	}
	a.transcript = nil
	return nil
}

func (p *transcriptPager) Key(a *app, k tea.KeyPressMsg) tea.Cmd {
	lines := p.lines(a)
	bodyH := p.bodyHeight(a.h)
	maxScroll := max(0, len(lines)-bodyH)
	if p.scroll > maxScroll {
		p.scroll = maxScroll
	}
	pageStep := max(1, bodyH-2)
	halfStep := max(1, bodyH/2)

	switch k.String() {
	case "esc", "q":
		return a.exitTranscriptPager()
	case "pgup", "b":
		if p.scroll == 0 && a.conv != nil && a.conv.hasOlder && !a.conv.loadingOlder {
			return a.loadOlder()
		}
		p.scroll = max(0, p.scroll-pageStep)
	case "ctrl+u":
		if p.scroll == 0 && a.conv != nil && a.conv.hasOlder && !a.conv.loadingOlder {
			return a.loadOlder()
		}
		p.scroll = max(0, p.scroll-halfStep)
	case "pgdown", "pgdn":
		if p.scroll >= maxScroll {
			return a.exitTranscriptPager()
		}
		p.scroll = min(maxScroll, p.scroll+pageStep)
	case "f", "space", " ":
		p.scroll = min(maxScroll, p.scroll+pageStep)
	case "up", "k":
		if p.scroll == 0 && a.conv != nil && a.conv.hasOlder && !a.conv.loadingOlder {
			return a.loadOlder()
		}
		if p.scroll > 0 {
			p.scroll--
		}
	case "down", "j":
		if p.scroll < maxScroll {
			p.scroll++
		}
	case "home", "g":
		p.scroll = 0
	case "end", "G":
		p.scroll = maxScroll
	case "o":
		if a.conv != nil && a.conv.hasOlder && !a.conv.loadingOlder {
			return a.loadOlder()
		}
	case "ctrl+t":
		oldTotal := max(1, len(lines))
		ratio := float64(p.scroll) / float64(oldTotal)
		cmd := a.cycleWork()
		newLines := p.lines(a)
		newMax := max(0, len(newLines)-bodyH)
		p.scroll = min(newMax, max(0, int(ratio*float64(len(newLines)))))
		return cmd
	}
	return nil
}

func (p *transcriptPager) View(a *app, w, h int) string {
	w = max(w, 32)
	bodyH := p.bodyHeight(h)
	lines := p.lines(a)
	maxScroll := max(0, len(lines)-bodyH)
	if p.scroll > maxScroll {
		p.scroll = maxScroll
	}
	end := min(len(lines), p.scroll+bodyH)

	// Header bar (bounded to w so long session titles never wrap past 1 line).
	s := a.conv.session
	mark, mc := harnessMark(s.HarnessID())
	var headRight Line
	if badge := a.otherSessionsBadge(w); len(badge) > 0 {
		headRight = append(headRight, S(" ", SFaint))
		headRight = append(headRight, badge...)
		headRight = append(headRight, S(" ·", SFaint))
	}
	if s.CurrentTurnID != "" {
		headRight = append(headRight, S(" "+Spinner[a.frame%len(Spinner)]+" running ", SAccent))
	} else if s.HasBackgroundTasks() {
		headRight = append(headRight, S(" "+Spinner[a.frame%len(Spinner)]+" "+bgTaskShort(s.ActiveBackgroundTasks)+" ", SAgent))
	} else {
		headRight = append(headRight, S(" Transcript ", SFaint))
	}
	meta := " · " + harnessLabel(s.HarnessID()) + "/" + a.displayModel(s)
	maxLeft := max(12, w-headRight.Width()-2)
	prefixW := ansi.StringWidth("── " + mark + " ")
	titleBudget := max(8, maxLeft-prefixW)
	titleStr := sessionTitle(s)
	if ansi.StringWidth(titleStr)+ansi.StringWidth(meta) <= titleBudget {
		// Both fit cleanly.
	} else {
		meta = ""
		titleStr = ansi.Truncate(titleStr, titleBudget, "…")
	}
	headLeft := Line{
		S("── ", Fg(BorderDefault)),
		S(mark+" ", Fg(mc)),
		S(titleStr, SText.Bold(true)),
	}
	if meta != "" {
		headLeft = append(headLeft, S(meta, SMuted))
	}
	if pad := w - headLeft.Width() - headRight.Width(); pad > 1 {
		headLeft = append(headLeft, S(" "+strings.Repeat("─", pad-1), Fg(BorderDefault)))
	}
	head := spread(headLeft, headRight, w)

	// Scrollable body padded to exact viewport height so footer stays pinned.
	out := make([]string, 0, h)
	out = append(out, head.Paint(nil, 0))
	for i := p.scroll; i < end; i++ {
		out = append(out, lines[i])
	}
	for len(out) < bodyH+1 {
		out = append(out, "")
	}

	// Footer bar.
	pct := 100
	if maxScroll > 0 {
		pct = (p.scroll * 100) / maxScroll
	}
	pos := fmt.Sprintf("Lines %d–%d of %d (%d%%)", p.scroll+1, max(p.scroll+1, end), len(lines), pct)
	if p.scroll >= maxScroll {
		pos += " · bottom"
	} else if p.scroll == 0 {
		pos += " · top"
	}
	hint := "PgUp/PgDn · ↑/↓ · Ctrl+T tools (" + a.prefs.Work.String() + ")"
	if a.conv.hasOlder {
		hint += " · o older"
	}
	hint += " · Esc back"
	left := Line{S(pos, SMuted)}
	avail := max(10, w-left.Width()-2)
	right := Line{S(ansi.Truncate(hint, avail, "…"), SFaint)}
	out = append(out, spread(left, right, w).Paint(nil, 0))

	return strings.Join(out, "\n")
}
