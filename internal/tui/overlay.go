package tui

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
)

// overlay is any on-demand modal rendered inside the live bottom region
// without touching primary scrollback.
type overlay interface {
	Title() string
	Key(a *app, k tea.KeyPressMsg) tea.Cmd
	View(a *app, w, maxH int) []Line
}

// renderOverlayFrame wraps an overlay's lines in a crisp minimal top/bottom
// divider frame (no heavy box borders that break narrow Rex/tmux splits).
func renderOverlayFrame(ov overlay, a *app, w, maxH int) []Line {
	w = max(w, 28)
	title := ov.Title()
	head := Line{S("── ", Fg(BorderDefault)), S(title, SAccent.Bold(true)), S(" ", Fg(BorderDefault))}
	if rem := w - head.Width(); rem > 0 {
		head = append(head, S(strings.Repeat("─", rem), Fg(BorderDefault)))
	}
	body := ov.View(a, w, max(6, maxH-2))
	out := make([]Line, 0, len(body)+2)
	out = append(out, head)
	out = append(out, body...)
	return out
}

// ---------------------------------------------------------------- /sessions fuzzy picker

const (
	pickerSelNew     = "__new__"
	pickerSelMarkAll = "__mark_all__"
)

type pickerOverlay struct {
	filter      Editor
	projectIdx  int // 0 = All, 1..len(projects), last = Archived
	sel         int
	selID       string // anchored session ID (or pickerSelNew / pickerSelMarkAll) so live refreshes keep cursor on the same row
	lastSel     int
	preselected bool
}

func (p *pickerOverlay) selIDFor(idx int, rows []wire.Session, newIdx, markAllIdx int) string {
	switch {
	case idx >= 0 && idx < len(rows):
		return rows[idx].SessionID
	case idx == newIdx:
		return pickerSelNew
	case markAllIdx >= 0 && idx == markAllIdx:
		return pickerSelMarkAll
	default:
		return ""
	}
}

// syncSelection keeps p.sel anchored to the same session across live /sessions
// refreshes even when another session changes group or order above the cursor.
func (p *pickerOverlay) syncSelection(a *app, rows []wire.Session, newIdx, markAllIdx, total int) {
	if !p.preselected && len(rows) > 0 {
		p.preselected = true
		target := a.prefs.LastSession
		if a.conv != nil {
			target = a.conv.id
		}
		for i, s := range rows {
			if s.SessionID == target {
				p.sel = i
				break
			}
		}
		p.selID = p.selIDFor(p.sel, rows, newIdx, markAllIdx)
		p.lastSel = p.sel
		return
	}
	// If p.sel was adjusted externally (e.g. direct test assignment), follow it.
	if p.selID != "" && p.sel == p.lastSel {
		switch p.selID {
		case pickerSelNew:
			p.sel = newIdx
		case pickerSelMarkAll:
			if markAllIdx >= 0 {
				p.sel = markAllIdx
			}
		default:
			for i, s := range rows {
				if s.SessionID == p.selID {
					p.sel = i
					break
				}
			}
		}
	}
	if p.sel >= total {
		p.sel = max(0, total-1)
	}
	if p.sel < 0 {
		p.sel = 0
	}
	p.selID = p.selIDFor(p.sel, rows, newIdx, markAllIdx)
	p.lastSel = p.sel
}

func (a *app) openPicker(initialQuery string) tea.Cmd {
	ov := &pickerOverlay{}
	if initialQuery != "" {
		ov.filter.Insert(initialQuery)
	}
	a.ov = ov
	return a.list()
}

func (p *pickerOverlay) Title() string { return "Sessions  (Ctrl+P)" }

func (p *pickerOverlay) projectTabs(a *app) []struct{ id, label string } {
	tabs := []struct{ id, label string }{{"", "All"}, {wire.DefaultProjectID, wire.DefaultProjectName}}
	for _, pr := range a.projects {
		if pr.ProjectID != wire.DefaultProjectID && pr.ClosingAt.IsZero() {
			tabs = append(tabs, struct{ id, label string }{pr.ProjectID, pr.Name})
		}
	}
	tabs = append(tabs, struct{ id, label string }{"__archived__", "Archived"})
	return tabs
}

func (p *pickerOverlay) filtered(a *app) []wire.Session {
	tabs := p.projectTabs(a)
	if p.projectIdx >= len(tabs) {
		p.projectIdx = 0
	}
	tab := tabs[p.projectIdx]
	src := a.sessions
	if tab.id == "__archived__" {
		src = a.archived
	}
	q := strings.TrimSpace(p.filter.Value())
	var out []wire.Session
	for _, s := range src {
		if tab.id != "" && tab.id != "__archived__" && sessionutil.ProjectOf(s) != tab.id {
			continue
		}
		if q != "" {
			hay := sessionTitle(s) + " " + s.HarnessID() + " " + s.Model + " " + s.SessionID
			if !Fuzzy(q, hay) {
				continue
			}
		}
		out = append(out, s)
	}
	if tab.id == "__archived__" {
		sort.SliceStable(out, func(i, j int) bool {
			if !out[i].ArchivedAt.Equal(out[j].ArchivedAt) {
				return out[i].ArchivedAt.After(out[j].ArchivedAt)
			}
			if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].CreatedAt.After(out[j].CreatedAt)
			}
			return out[i].SessionID < out[j].SessionID
		})
		return out
	}
	sort.SliceStable(out, func(i, j int) bool {
		gi := api.StandingOf(out[i], a.prefs.Reviewed[out[i].SessionID], false).Group
		gj := api.StandingOf(out[j], a.prefs.Reviewed[out[j].SessionID], false).Group
		if gi != gj {
			return gi < gj
		}
		ai, aj := sessionutil.Activity(out[i]), sessionutil.Activity(out[j])
		if !ai.Equal(aj) {
			return ai.After(aj)
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

func (p *pickerOverlay) Key(a *app, k tea.KeyPressMsg) tea.Cmd {
	rows := p.filtered(a)
	var unreadRows []wire.Session
	for _, s := range rows {
		if api.Unread(s, a.prefs.Reviewed[s.SessionID]) {
			unreadRows = append(unreadRows, s)
		}
	}
	hasMarkAll := len(unreadRows) > 0
	newIdx := len(rows)
	markAllIdx := -1
	total := len(rows) + 1 // sessions + "+ New session"
	if hasMarkAll {
		markAllIdx = total
		total++
	}
	p.syncSelection(a, rows, newIdx, markAllIdx, total)

	toggleRead := func() tea.Cmd {
		if p.sel < 0 || p.sel >= len(rows) {
			return nil
		}
		s := rows[p.sel]
		if api.Unread(s, a.prefs.Reviewed[s.SessionID]) {
			a.updatePrefs(func(pr *prefs.Prefs) { pr.Read([]wire.Session{s}) })
			a.flash("Marked "+sessionTitle(s)+" read", false)
		} else if s.LatestTerminalTurnID != "" {
			a.updatePrefs(func(pr *prefs.Prefs) { pr.Unread(s.SessionID) })
			a.flash("Marked "+sessionTitle(s)+" unread", false)
		} else {
			a.flash("No finished reply to mark read/unread yet", false)
		}
		return nil
	}
	markAllRead := func() tea.Cmd {
		if len(unreadRows) == 0 {
			a.flash("Everything here is already read", false)
			return nil
		}
		a.updatePrefs(func(pr *prefs.Prefs) { pr.Read(unreadRows) })
		a.flash("Marked all sessions read", false)
		return nil
	}

	switch k.String() {
	case "esc":
		if a.conv != nil {
			a.ov = nil
			return nil
		}
		return a.quit()
	case "tab":
		tabs := p.projectTabs(a)
		p.projectIdx = (p.projectIdx + 1) % len(tabs)
		p.sel = 0
		p.selID = ""
		return nil
	case "shift+tab":
		tabs := p.projectTabs(a)
		p.projectIdx = (p.projectIdx + len(tabs) - 1) % len(tabs)
		p.sel = 0
		p.selID = ""
		return nil
	case "ctrl+n":
		return a.openNewSession("")
	case "ctrl+r":
		return toggleRead()
	case "alt+r":
		return markAllRead()
	case "up", "ctrl+k":
		if p.sel > 0 {
			p.sel--
			p.selID = p.selIDFor(p.sel, rows, newIdx, markAllIdx)
			p.lastSel = p.sel
		}
		return nil
	case "down", "ctrl+j":
		if p.sel < total-1 {
			p.sel++
			p.selID = p.selIDFor(p.sel, rows, newIdx, markAllIdx)
			p.lastSel = p.sel
		}
		return nil
	case "enter":
		if p.sel == newIdx {
			return a.openNewSession("")
		}
		if hasMarkAll && p.sel == markAllIdx {
			return markAllRead()
		}
		chosen := rows[p.sel]
		a.ov = nil
		return a.attachSession(chosen)
	}
	before := p.filter.Value()
	p.filter.Key(k, max(20, a.w-10))
	if p.filter.Value() != before {
		p.sel = 0
		p.selID = ""
	}
	return nil
}

func (p *pickerOverlay) View(a *app, w, maxH int) []Line {
	tabs := p.projectTabs(a)
	if p.projectIdx >= len(tabs) {
		p.projectIdx = 0
	}
	isArchived := tabs[p.projectIdx].id == "__archived__"
	rows := p.filtered(a)
	unreadCount := 0
	for _, s := range rows {
		if api.Unread(s, a.prefs.Reviewed[s.SessionID]) {
			unreadCount++
		}
	}
	newIdx := len(rows)
	markAllIdx := -1
	total := len(rows) + 1
	if unreadCount > 0 {
		markAllIdx = total
		total++
	}
	p.syncSelection(a, rows, newIdx, markAllIdx, total)

	var out []Line
	// Project filter tabs.
	var tabLine Line
	for i, t := range tabs {
		if i > 0 {
			tabLine = append(tabLine, S("  ", SFaint))
		}
		st := SFaint
		if i == p.projectIdx {
			st = SAccent.Bold(true)
		}
		tabLine = append(tabLine, S(t.label, st))
	}
	out = append(out, tabLine)

	ph := "Filter sessions… (Ctrl+R read/unread · Tab project · Ctrl+N new)"
	if w < 72 {
		ph = "Filter… (Ctrl+R read · Tab project)"
	}
	ed := p.filter.Lines(max(12, w-4), 1, SText, ph, true)
	out = append(out, append(Line{S("/ ", SAccent)}, ed[0]...))

	if !a.listed {
		out = append(out, Line{S("  "+Spinner[a.frame%len(Spinner)]+" Loading sessions…", SMuted)})
		return out
	}

	// Build display rows with explicit section headers so sort order is obvious.
	type dispRow struct {
		header string
		selIdx int // -1 for header, 0..len(rows)-1 for session, newIdx for "+ New session", markAllIdx for "Mark all read"
	}
	var disp []dispRow
	groupName := func(g api.Group) string {
		switch g {
		case api.NeedsYou:
			return "NEEDS YOU · unread, sign-in, or error"
		case api.Running:
			return "RUNNING · active or waking"
		default:
			return "RESTING · recent first"
		}
	}
	lastGroup := api.Group(-1)
	if isArchived && len(rows) > 0 {
		disp = append(disp, dispRow{header: "ARCHIVED · newest first", selIdx: -1})
	}
	for i, s := range rows {
		if !isArchived {
			g := api.StandingOf(s, a.prefs.Reviewed[s.SessionID], false).Group
			if g != lastGroup {
				lastGroup = g
				disp = append(disp, dispRow{header: groupName(g), selIdx: -1})
			}
		}
		disp = append(disp, dispRow{selIdx: i})
	}
	disp = append(disp, dispRow{selIdx: newIdx})
	if markAllIdx >= 0 {
		disp = append(disp, dispRow{selIdx: markAllIdx})
	}

	// Find display row matching p.sel and keep it scrolled into view.
	selDisp := 0
	for i, d := range disp {
		if d.selIdx == p.sel {
			selDisp = i
			break
		}
	}
	listH := max(3, maxH-4)
	start := 0
	if selDisp >= listH {
		start = selDisp - listH + 1
	}
	// If the row immediately above start is the header for our first visible item, include it when possible.
	if start > 0 && disp[start-1].selIdx == -1 && selDisp-start < listH-1 {
		start--
	}
	end := min(len(disp), start+listH)

	for _, d := range disp[start:end] {
		if d.selIdx == -1 {
			out = append(out, Line{S("  "+d.header, SFaint)})
			continue
		}
		selected := d.selIdx == p.sel
		prefix := "  "
		if selected {
			prefix = "▸ "
		}
		if d.selIdx == newIdx {
			st := SAccent
			if selected {
				st = SAccent.Bold(true)
			}
			row := Line{S(prefix, st), S("+ New session", st)}
			if selected {
				row = highlightLine(row, SelBg, w)
			}
			out = append(out, row)
			continue
		}
		if markAllIdx >= 0 && d.selIdx == markAllIdx {
			st := SMuted
			if selected {
				st = SText.Bold(true)
			}
			label := "✓ Mark all read"
			if unreadCount > 1 {
				label = "✓ Mark all read (" + strconv.Itoa(unreadCount) + ")"
			}
			row := Line{S(prefix, SAccent), S(label, st)}
			if selected {
				row = highlightLine(row, SelBg, w)
			}
			out = append(out, row)
			continue
		}
		s := rows[d.selIdx]
		standing := api.StandingOf(s, a.prefs.Reviewed[s.SessionID], false)
		unread := api.Unread(s, a.prefs.Reviewed[s.SessionID])

		dot := S("  ", SFaint)
		if unread {
			dot = S("● ", SAccent)
		} else if a.conv != nil && a.conv.id == s.SessionID {
			dot = S("◆ ", SOk)
		}

		statusSt := standingStyle(standing.Word, false)
		if selected {
			if statusSt.GetForeground() == TextFaint {
				statusSt = SText.Bold(true)
			} else {
				statusSt = statusSt.Bold(true)
			}
		}

		spec := harnessLabel(s.HarnessID())
		if w >= 92 {
			if m := strings.TrimSpace(s.Model); m != "" && !strings.EqualFold(m, "default") {
				spec += "/" + m
			}
		}
		metaStr := standing.Word
		if w >= 66 {
			metaStr = spec + " · " + standing.Word + " · " + ago(sessionutil.Activity(s), a.now)
		} else if w >= 48 {
			metaStr = standing.Word + " · " + ago(sessionutil.Activity(s), a.now)
		}
		var right Line
		if a.hasDraft(s.SessionID) {
			draftSt := SWarn
			sepSt := SFaint
			if selected {
				draftSt = SWarn.Bold(true)
				sepSt = SSec
			}
			right = append(right, S("draft", draftSt), S(" · ", sepSt))
		}
		right = append(right, S(metaStr, statusSt))
		nameSt := SSec
		if selected {
			nameSt = SText.Bold(true)
		}
		leftW := max(10, w-right.Width()-6)
		left := Line{S(prefix, SAccent), dot, S(ansi.Truncate(sessionTitle(s), leftW, "…"), nameSt)}
		row := spread(left, right, w)
		if selected {
			row = highlightLine(row, SelBg, w)
		}
		out = append(out, row)
	}

	hint := "  Enter attach · Ctrl+R toggle read · Tab project · Ctrl+N new · Esc close"
	if w < 78 {
		hint = "  Enter attach · Ctrl+R read · Tab project · Ctrl+N new"
	}
	out = append(out, Line{S(ansi.Truncate(hint, w, "…"), SFaint)})
	return out
}

// ---------------------------------------------------------------- /new modal

type newSessionForm struct {
	projectIdx  int
	agentIdx    int
	modelIdx    int
	customModel string
	effortIdx   int
	fastMode    bool
	name        string
	prompt      string
	selectedRep map[string]bool
	errMsg      string
}

func (a *app) openNewSession(initialPrompt string) tea.Cmd {
	f := &newSessionForm{
		prompt:      initialPrompt,
		selectedRep: map[string]bool{},
	}
	f.applyProjectDefaults(a)
	var cmds []tea.Cmd
	if len(a.agents) == 0 {
		cmds = append(cmds, a.loadAgents())
	}
	if !a.reposLoaded {
		cmds = append(cmds, a.loadRepos())
	}
	a.ov = a.buildNewSessionOverlay(f)
	return tea.Batch(cmds...)
}

func (f *newSessionForm) projects(a *app) []wire.Project {
	return sessionutil.OpenProjects(a.projects)
}

func (f *newSessionForm) currentAgent(a *app) wire.AgentSpec {
	if len(a.agents) == 0 {
		return wire.AgentSpec{ID: "claude", Label: "Claude Code", DefaultModel: "default"}
	}
	if f.agentIdx >= len(a.agents) {
		f.agentIdx = 0
	}
	return a.agents[f.agentIdx]
}

func (f *newSessionForm) currentModel(a *app) wire.AgentModelSpec {
	ag := f.currentAgent(a)
	if f.modelIdx == len(ag.Models) {
		id := strings.TrimSpace(f.customModel)
		if id == "" {
			id = "custom…"
		}
		ms := wire.AgentModelSpec{ID: id, Label: id, SupportsReasoningEffort: true, Efforts: []wire.ReasoningEffort{"low", "medium", "high"}, DefaultEffort: "high"}
		for _, m := range ag.Models {
			if m.ID == ag.DefaultModel || m.ID == "default" {
				ms.SupportsReasoningEffort, ms.Efforts, ms.DefaultEffort = m.SupportsReasoningEffort, m.Efforts, m.DefaultEffort
				break
			}
		}
		return ms
	}
	if len(ag.Models) == 0 {
		return wire.AgentModelSpec{ID: "default", Label: "CLI Default"}
	}
	if f.modelIdx >= len(ag.Models) {
		f.modelIdx = 0
	}
	return ag.Models[f.modelIdx]
}

func (f *newSessionForm) applyProjectDefaults(a *app) {
	ps := f.projects(a)
	if f.projectIdx >= len(ps) {
		f.projectIdx = 0
	}
	p := ps[f.projectIdx]
	f.selectedRep = map[string]bool{}
	for _, r := range p.Repositories {
		f.selectedRep[strings.ToLower(r.Repository)] = true
	}
	if p.Agent != nil {
		if p.Agent.Agent != "" {
			for i, ag := range a.agents {
				if strings.EqualFold(ag.ID, p.Agent.Agent) {
					f.agentIdx = i
					break
				}
			}
		}
		ag := f.currentAgent(a)
		f.modelIdx = 0
		if p.Agent.Model != "" {
			found := false
			for i, m := range ag.Models {
				if m.ID == p.Agent.Model {
					f.modelIdx, found = i, true
					break
				}
			}
			if !found {
				f.modelIdx = len(ag.Models)
				f.customModel = p.Agent.Model
			}
		}
		f.syncEffortDefault(a, p.Agent.ReasoningEffort)
	} else {
		f.syncEffortDefault(a, "")
	}
}

func (f *newSessionForm) syncEffortDefault(a *app, prefer wire.ReasoningEffort) {
	ms := f.currentModel(a)
	f.effortIdx = 0
	if !ms.SupportsReasoningEffort || len(ms.Efforts) == 0 {
		return
	}
	target := prefer
	if target == "" {
		target = ms.DefaultEffort
	}
	if i := slices.Index(ms.Efforts, target); i >= 0 {
		f.effortIdx = i
	}
}

func (a *app) buildNewSessionOverlay(f *newSessionForm) *listOverlay {
	ov := &listOverlay{
		kind:  ovNewSession,
		title: "New session",
		hint:  "↑/↓ move · ←/→ cycle · Enter edit/create · Esc cancel",
		onReload: func(a *app, what string) {
			if what == "agents" {
				f.applyProjectDefaults(a)
			}
			a.refreshListOverlay(ovNewSession, func(*listOverlay) *listOverlay { return a.buildNewSessionOverlay(f) })
		},
	}
	if a.agentsLoading && len(a.agents) == 0 {
		ov.loading = "Loading harnesses & models…"
		return ov
	}
	if f.errMsg != "" {
		ov.headerFn = func(a *app, w int) []Line { return []Line{{S("  ✕ "+f.errMsg, SDanger)}} }
	}
	refresh := func(a *app) {
		a.refreshListOverlay(ovNewSession, func(*listOverlay) *listOverlay { return a.buildNewSessionOverlay(f) })
	}
	promptInput := func(label, initial string, multiline bool, apply func(string)) {
		var ed Editor
		if initial != "" {
			ed.Insert(initial)
		}
		ov.input = &inputPrompt{
			label:     label,
			editor:    ed,
			multiline: multiline,
			submit: func(a *app, val string) tea.Cmd {
				apply(val)
				refresh(a)
				return nil
			},
		}
	}

	ps := f.projects(a)
	projName := wire.DefaultProjectName
	if f.projectIdx < len(ps) {
		projName = ps[f.projectIdx].Name
	}
	ag := f.currentAgent(a)
	ms := f.currentModel(a)
	modelVal := formatModelOptionLabel(ag, ms)
	if f.modelIdx == len(ag.Models) {
		if v := strings.TrimSpace(f.customModel); v != "" {
			modelVal = "custom: " + v + " (Enter to edit)"
		} else {
			modelVal = "Custom model ID… (Enter to type)"
		}
	}
	cycleProj := func(a *app, dir int) tea.Cmd {
		if len(ps) > 0 {
			f.projectIdx = (f.projectIdx + dir + len(ps)) % len(ps)
			f.applyProjectDefaults(a)
			refresh(a)
		}
		return nil
	}
	cycleAgent := func(a *app, dir int) tea.Cmd {
		if len(a.agents) > 0 {
			f.agentIdx = (f.agentIdx + dir + len(a.agents)) % len(a.agents)
			f.modelIdx = 0
			if a.agents[f.agentIdx].ID != "codex" {
				f.fastMode = false
			}
			f.syncEffortDefault(a, "")
			refresh(a)
		}
		return nil
	}
	cycleModel := func(a *app, dir int) tea.Cmd {
		total := len(ag.Models) + 1
		f.modelIdx = (f.modelIdx + dir + total) % total
		f.syncEffortDefault(a, "")
		refresh(a)
		return nil
	}

	ov.items = append(ov.items,
		listItem{label: "Project", value: "◂ " + projName + " ▸", cycle: cycleProj, run: func(a *app) tea.Cmd { return cycleProj(a, 1) }},
		listItem{label: "Harness", value: "◂ " + ag.Label + " (" + ag.ID + ") ▸", cycle: cycleAgent, run: func(a *app) tea.Cmd { return cycleAgent(a, 1) }},
		listItem{label: "Model", value: "◂ " + modelVal + " ▸", cycle: cycleModel, run: func(a *app) tea.Cmd {
			if f.modelIdx == len(ag.Models) {
				promptInput("Custom model ID:", f.customModel, false, func(v string) { f.customModel = v })
				return nil
			}
			return cycleModel(a, 1)
		}},
	)
	if ms.SupportsReasoningEffort && len(ms.Efforts) > 0 {
		effortVal := string(ms.Efforts[min(f.effortIdx, len(ms.Efforts)-1)])
		cycleEffort := func(a *app, dir int) tea.Cmd {
			f.effortIdx = (f.effortIdx + dir + len(ms.Efforts)) % len(ms.Efforts)
			refresh(a)
			return nil
		}
		ov.items = append(ov.items, listItem{label: "Effort", value: "◂ " + effortVal + " ▸", cycle: cycleEffort, run: func(a *app) tea.Cmd { return cycleEffort(a, 1) }})
	}
	if ag.ID == "codex" {
		fm := "off"
		if f.fastMode {
			fm = "on (fast tier)"
		}
		toggleFast := func(a *app, _ int) tea.Cmd {
			f.fastMode = !f.fastMode
			refresh(a)
			return nil
		}
		ov.items = append(ov.items, listItem{label: "Fast mode", value: "◂ " + fm + " ▸", cycle: toggleFast, run: func(a *app) tea.Cmd { return toggleFast(a, 1) }})
	}

	nameVal := strings.TrimSpace(f.name)
	if nameVal == "" {
		nameVal = "(auto-generated)"
	}
	promptVal := strings.TrimSpace(f.prompt)
	if promptVal == "" {
		promptVal = "(optional)"
	}
	ov.items = append(ov.items,
		listItem{label: "Name", value: nameVal, run: func(a *app) tea.Cmd {
			promptInput("Session name (blank for auto):", f.name, false, func(v string) { f.name = v })
			return nil
		}},
		listItem{label: "Repos", valueFn: func(a *app) string {
			var names []string
			for k, v := range f.selectedRep {
				if v {
					names = append(names, k)
				}
			}
			sort.Strings(names)
			if a.reposLoading {
				if len(names) > 0 {
					return strings.Join(names, ", ") + " · " + Spinner[a.frame%len(Spinner)] + " loading repos…"
				}
				return Spinner[a.frame%len(Spinner)] + " loading repositories…"
			}
			if len(names) == 0 {
				return "none (Enter to pick)"
			}
			return strings.Join(names, ", ") + " (Enter to pick)"
		}, run: func(a *app) tea.Cmd {
			a.ov = ov.push(a.buildNewSessionReposOverlay(f))
			if !a.reposLoaded && !a.reposLoading {
				return a.loadRepos()
			}
			return nil
		}},
		listItem{label: "Prompt", value: promptVal, run: func(a *app) tea.Cmd {
			promptInput("Initial prompt (optional):", f.prompt, true, func(v string) { f.prompt = v })
			return nil
		}},
		listItem{label: "[ Create session ]", accent: true, run: func(a *app) tea.Cmd { return f.submit(a, ov) }},
	)
	ov.onKey = func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
		if k.String() == "tab" && ov.sel < len(ov.items)-1 {
			ov.sel++
			return nil, true
		}
		return nil, false
	}
	return ov
}

func (a *app) buildNewSessionReposOverlay(f *newSessionForm) *listOverlay {
	ov := &listOverlay{
		kind:  ovNewSessionRepos,
		title: "New session · GitHub repositories",
		hint:  "Space/Enter toggle · Esc done",
		onReload: func(a *app, what string) {
			if what == "repos" {
				a.refreshListOverlay(ovNewSessionRepos, func(*listOverlay) *listOverlay { return a.buildNewSessionReposOverlay(f) })
			}
		},
	}
	switch {
	case a.reposLoading:
		ov.loading = "Loading GitHub repositories…"
		return ov
	case a.reposErr != "":
		ov.headerFn = func(a *app, w int) []Line {
			return []Line{{S("  ✕ Could not load repositories: "+a.reposErr, SDanger)}}
		}
		return ov
	case len(a.repos) == 0:
		ov.headerFn = func(a *app, w int) []Line {
			return []Line{{S("  No GitHub repositories connected. Connect via barad git login.", SFaint)}}
		}
		return ov
	}
	for _, r := range a.repos {
		repo := r
		key := strings.ToLower(repo.FullName)
		mark := "☐ "
		if f.selectedRep[key] {
			mark = "☑ "
		}
		toggle := func(a *app) tea.Cmd {
			f.selectedRep[key] = !f.selectedRep[key]
			a.refreshListOverlay(ovNewSessionRepos, func(*listOverlay) *listOverlay { return a.buildNewSessionReposOverlay(f) })
			return nil
		}
		ov.items = append(ov.items, listItem{
			label: mark + repo.FullName,
			run:   toggle,
			cycle: func(a *app, _ int) tea.Cmd { return toggle(a) },
		})
	}
	return ov
}

func (f *newSessionForm) submit(a *app, ov *listOverlay) tea.Cmd {
	ag := f.currentAgent(a)
	ms := f.currentModel(a)
	modelID := ms.ID
	if f.modelIdx == len(ag.Models) {
		modelID = strings.TrimSpace(f.customModel)
		if modelID == "" {
			f.errMsg = "Enter a custom model ID or pick one from the list"
			a.refreshListOverlay(ovNewSession, func(*listOverlay) *listOverlay { return a.buildNewSessionOverlay(f) })
			return nil
		}
	}
	var effort wire.ReasoningEffort
	if ms.SupportsReasoningEffort && len(ms.Efforts) > 0 && f.effortIdx < len(ms.Efforts) {
		effort = ms.Efforts[f.effortIdx]
	}
	ps := f.projects(a)
	projID := wire.DefaultProjectID
	if f.projectIdx < len(ps) {
		projID = ps[f.projectIdx].ProjectID
	}
	var repoReqs []api.RepositoryRequest
	added := map[string]bool{}
	for _, r := range a.repos {
		key := strings.ToLower(r.FullName)
		if f.selectedRep[key] && !added[key] {
			added[key] = true
			repoReqs = append(repoReqs, api.RepositoryRequest{SourceID: r.SourceID, Repository: r.FullName})
		}
	}
	if f.projectIdx < len(ps) {
		for _, r := range ps[f.projectIdx].Repositories {
			key := strings.ToLower(r.Repository)
			if f.selectedRep[key] && !added[key] {
				added[key] = true
				repoReqs = append(repoReqs, api.RepositoryRequest{SourceID: r.SourceID, Repository: r.Repository})
			}
		}
	}
	in := api.NewSession{
		Name:            strings.TrimSpace(f.name),
		Agent:           ag.ID,
		Model:           modelID,
		ReasoningEffort: effort,
		FastMode:        ag.ID == "codex" && f.fastMode,
		ProjectID:       projID,
		Repositories:    repoReqs,
	}
	prompt := strings.TrimSpace(f.prompt)
	f.errMsg = ""
	ov.loading = "Creating session…"
	return call(func(ctx context.Context) (*wire.Session, error) {
		s, err := a.api.CreateSession(ctx, in)
		if err != nil {
			return nil, err
		}
		if prompt != "" {
			_, _ = a.api.SendMessage(ctx, s.SessionID, sessionutil.RandomID("msg_", 8), prompt, nil)
		}
		return s, nil
	}, func(s *wire.Session, err error) tea.Msg {
		if err != nil {
			f.errMsg = err.Error()
		}
		return createdMsg{session: s, err: err}
	})
}

// ---------------------------------------------------------------- /model overlay

func (a *app) openModelOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	var cmd tea.Cmd
	if len(a.agents) == 0 {
		cmd = a.loadAgents()
	}
	a.ov = a.buildModelOverlay("")
	return cmd
}

func (a *app) agentSpecFor(id string) wire.AgentSpec {
	for _, ag := range a.agents {
		if strings.EqualFold(ag.ID, id) {
			return ag
		}
	}
	return wire.AgentSpec{ID: id, Label: harnessLabel(id), DefaultModel: "default"}
}

func effortsForModel(ag wire.AgentSpec, modelID string) []wire.ReasoningEffort {
	for _, ms := range ag.Models {
		if ms.ID == modelID && ms.SupportsReasoningEffort {
			return ms.Efforts
		}
	}
	for _, ms := range ag.Models {
		if (ms.ID == ag.DefaultModel || ms.ID == "default") && ms.SupportsReasoningEffort {
			return ms.Efforts
		}
	}
	return nil
}

func (a *app) buildModelOverlay(errMsg string) *listOverlay {
	ov := &listOverlay{
		kind:  ovModel,
		title: "Model & Reasoning",
		hint:  "↑/↓ move · Enter apply · ←/→ cycle effort/fast · Esc close",
		onReload: func(a *app, what string) {
			if what == "agents" {
				a.refreshListOverlay(ovModel, func(*listOverlay) *listOverlay { return a.buildModelOverlay("") })
			}
		},
	}
	if a.conv == nil {
		return ov
	}
	if a.agentsLoading && len(a.agents) == 0 {
		ov.loading = "Loading models…"
		return ov
	}
	s := a.conv.session
	ag := a.agentSpecFor(s.HarnessID())
	efforts := effortsForModel(ag, s.Model)
	turnActive := s.CurrentTurnID != ""

	ov.headerFn = func(a *app, w int) []Line {
		var lines []Line
		if turnActive {
			lines = append(lines, Line{S("⚠ Turn active — model switching is locked until the turn ends", SWarn)})
		}
		if errMsg != "" {
			lines = append(lines, Line{S("  ✕ "+errMsg, SDanger)})
		}
		return lines
	}

	save := func(a *app, modelID string, effort wire.ReasoningEffort, fast bool) tea.Cmd {
		st := api.SettingsOf(s)
		st.Model = modelID
		st.ReasoningEffort = effort
		st.FastMode = fast
		ov.loading = "Saving model settings…"
		return call(func(ctx context.Context) (*wire.Session, error) {
			return a.api.UpdateSettings(ctx, s.SessionID, st)
		}, func(updated *wire.Session, err error) tea.Msg {
			return effectMsg(func(a *app) tea.Cmd {
				if err != nil {
					a.refreshListOverlay(ovModel, func(*listOverlay) *listOverlay { return a.buildModelOverlay(err.Error()) })
					return nil
				}
				if a.conv != nil && updated != nil && a.conv.id == updated.SessionID {
					a.conv.session = *updated
				}
				a.ov = nil
				a.flash("Updated model settings", false)
				return a.list()
			})
		})
	}

	inCatalog := false
	for _, ms := range ag.Models {
		spec := ms
		if spec.ID == s.Model {
			inCatalog = true
		}
		lbl := formatModelOptionLabel(ag, spec)
		if !strings.EqualFold(spec.ID, "default") && !strings.EqualFold(spec.Label, spec.ID) {
			lbl += " (" + spec.ID + ")"
		}
		val := ""
		if spec.ID == s.Model {
			val = "✓"
		}
		ov.items = append(ov.items, listItem{label: lbl, value: val, run: func(a *app) tea.Cmd {
			if turnActive && spec.ID != s.Model {
				a.refreshListOverlay(ovModel, func(*listOverlay) *listOverlay {
					return a.buildModelOverlay("Model cannot be changed while a turn is active (press Esc in chat to stop)")
				})
				return nil
			}
			effort := s.ReasoningEffort
			if effs := effortsForModel(ag, spec.ID); len(effs) > 0 && !slices.Contains(effs, effort) {
				effort = spec.DefaultEffort
				if effort == "" {
					effort = effs[0]
				}
			}
			return save(a, spec.ID, effort, s.FastMode)
		}})
	}

	customLabel, customVal := "Custom model ID…", ""
	if !inCatalog && s.Model != "" {
		customLabel, customVal = "Custom model ID: "+s.Model, "✓"
	}
	ov.items = append(ov.items, listItem{label: customLabel, value: customVal, run: func(a *app) tea.Cmd {
		if turnActive {
			a.refreshListOverlay(ovModel, func(*listOverlay) *listOverlay {
				return a.buildModelOverlay("Model cannot be changed while a turn is active")
			})
			return nil
		}
		ov.input = &inputPrompt{
			label: "Custom model ID:",
			submit: func(a *app, v string) tea.Cmd {
				if v == "" {
					return nil
				}
				return save(a, v, s.ReasoningEffort, s.FastMode)
			},
		}
		return nil
	}})

	if len(efforts) > 0 {
		cycleEffort := func(a *app, dir int) tea.Cmd {
			i := slices.Index(efforts, s.ReasoningEffort)
			if i < 0 {
				i = 0
			}
			return save(a, s.Model, efforts[(i+dir+len(efforts))%len(efforts)], s.FastMode)
		}
		ov.items = append(ov.items, listItem{
			label: "Reasoning effort",
			value: "◂ " + string(s.ReasoningEffort) + " ▸",
			cycle: cycleEffort,
			run:   func(a *app) tea.Cmd { return cycleEffort(a, 1) },
		})
	}
	if ag.ID == "codex" {
		fm := "off"
		if s.FastMode {
			fm = "on (fast service tier)"
		}
		toggleFast := func(a *app, _ int) tea.Cmd { return save(a, s.Model, s.ReasoningEffort, !s.FastMode) }
		ov.items = append(ov.items, listItem{
			label: "Codex fast mode",
			value: "◂ " + fm + " ▸",
			cycle: toggleFast,
			run:   func(a *app) tea.Cmd { return toggleFast(a, 1) },
		})
	}
	return ov
}

// formatModelOptionLabel renders a catalog model option, annotating "default"
// with the actual resolved model name in parentheses when known
// (e.g. "CLI Default (gemini-4-neon)").
func formatModelOptionLabel(ag wire.AgentSpec, ms wire.AgentModelSpec) string {
	lbl := strings.TrimSpace(ms.Label)
	if lbl == "" {
		lbl = ms.ID
	}
	if strings.EqualFold(ms.ID, "default") {
		if resolved := sessionutil.ResolvedDefaultModel(ag); resolved != "" {
			return lbl + " (" + resolved + ")"
		}
	}
	return lbl
}

// displayModel formats a session's model for headers and status footers,
// showing "default (<resolved>)" when using the harness default and the actual
// model name is known from GET /agents.
func (a *app) displayModel(s wire.Session) string {
	return sessionutil.DisplayModel(s, a.agents)
}
