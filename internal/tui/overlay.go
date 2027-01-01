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

func (p *pickerOverlay) Animating(*app) bool { return false }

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
	a.openModal(ov)
	return a.list()
}

func (p *pickerOverlay) projectTabs(a *app) []struct{ id, label string } {
	tabs := []struct{ id, label string }{{"", "All"}, {wire.DefaultProjectID, wire.DefaultProjectName}}
	for _, pr := range a.projects.data {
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

func (p *pickerOverlay) Update(a *app, msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case tea.PasteMsg:
		p.filter.SingleLine = true
		p.filter.Insert(m.Content)
		p.sel = 0
		p.selID = ""
		return nil
	case tea.KeyPressMsg:
		return p.key(a, m)
	}
	return nil
}

func (p *pickerOverlay) key(a *app, k tea.KeyPressMsg) tea.Cmd {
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
			a.closeModals()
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
		a.closeModals()
		return a.attachSession(chosen)
	}
	p.filter.SingleLine = true
	before := p.filter.Value()
	p.filter.Key(k, max(20, a.w-10))
	if p.filter.Value() != before {
		p.sel = 0
		p.selID = ""
	}
	return nil
}

func (p *pickerOverlay) View(a *app, w, h int) []string {
	return modalFrame(a, "Sessions  (Ctrl+P)", p.bodyLines(a, max(w, 28), max(6, h-3)), w, h)
}

func (p *pickerOverlay) bodyLines(a *app, w, maxH int) []Line {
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

	type dispRow struct {
		header string
		selIdx int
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

type newSessionField uint8

const (
	nsProject newSessionField = iota
	nsHarness
	nsModel
	nsEffort
	nsFast
	nsName
	nsRepos
	nsPrompt
	nsSubmit
)

type newSessionModal struct {
	projectIdx  int
	agentIdx    int
	modelIdx    int
	customModel string
	effortIdx   int
	fastMode    bool
	name        string
	promptText  string
	selectedRep map[string]bool
	touched     bool
	errMsg      string
	busy        string
	reqGen      uint64
	nav         listNav
	pr          promptState
}

func (a *app) openNewSession(initialPrompt string) tea.Cmd {
	m := &newSessionModal{
		promptText:  initialPrompt,
		selectedRep: map[string]bool{},
	}
	m.applyProjectDefaults(a)
	var cmds []tea.Cmd
	if len(a.agents.data) == 0 {
		cmds = append(cmds, a.loadAgents())
	}
	if !a.projects.loaded && !a.projects.loading {
		cmds = append(cmds, a.loadProjects())
	}
	if !a.repos.loaded {
		cmds = append(cmds, a.loadRepos())
	}
	if _, ok := a.topModal().(*pickerOverlay); ok {
		a.pushModal(m)
	} else {
		a.openModal(m)
	}
	return tea.Batch(cmds...)
}

func (m *newSessionModal) Animating(a *app) bool {
	return m.busy != "" || (a.agents.loading && len(a.agents.data) == 0) || a.repos.loading
}

func (m *newSessionModal) projects(a *app) []wire.Project {
	return sessionutil.OpenProjects(a.projects.data)
}

func (m *newSessionModal) currentAgent(a *app) wire.AgentSpec {
	if len(a.agents.data) == 0 {
		return wire.AgentSpec{}
	}
	if m.agentIdx >= len(a.agents.data) {
		m.agentIdx = 0
	}
	return a.agents.data[m.agentIdx]
}

func (m *newSessionModal) currentModel(a *app) wire.AgentModelSpec {
	ag := m.currentAgent(a)
	if m.modelIdx == len(ag.Models) {
		id := strings.TrimSpace(m.customModel)
		if id == "" {
			id = "custom…"
		}
		ms := wire.AgentModelSpec{ID: id, Label: id, SupportsReasoningEffort: true, Efforts: []wire.ReasoningEffort{"low", "medium", "high"}, DefaultEffort: "high"}
		for _, spec := range ag.Models {
			if spec.ID == ag.DefaultModel || spec.ID == "default" {
				ms.SupportsReasoningEffort, ms.Efforts, ms.DefaultEffort = spec.SupportsReasoningEffort, spec.Efforts, spec.DefaultEffort
				break
			}
		}
		return ms
	}
	if len(ag.Models) == 0 {
		return wire.AgentModelSpec{ID: "default", Label: "CLI Default"}
	}
	if m.modelIdx >= len(ag.Models) {
		m.modelIdx = 0
	}
	return ag.Models[m.modelIdx]
}

func (m *newSessionModal) applyProjectDefaults(a *app) {
	ps := m.projects(a)
	if m.projectIdx >= len(ps) {
		m.projectIdx = 0
	}
	p := ps[m.projectIdx]
	m.selectedRep = map[string]bool{}
	for _, r := range p.Repositories {
		m.selectedRep[strings.ToLower(r.Repository)] = true
	}
	if p.Agent != nil {
		if p.Agent.Agent != "" {
			for i, ag := range a.agents.data {
				if strings.EqualFold(ag.ID, p.Agent.Agent) {
					m.agentIdx = i
					break
				}
			}
		}
		ag := m.currentAgent(a)
		m.modelIdx = 0
		if p.Agent.Model != "" {
			found := false
			for i, spec := range ag.Models {
				if spec.ID == p.Agent.Model {
					m.modelIdx, found = i, true
					break
				}
			}
			if !found {
				m.modelIdx = len(ag.Models)
				m.customModel = p.Agent.Model
			}
		}
		m.syncEffortDefault(a, p.Agent.ReasoningEffort)
	} else {
		m.syncEffortDefault(a, "")
	}
}

func (m *newSessionModal) syncEffortDefault(a *app, prefer wire.ReasoningEffort) {
	ms := m.currentModel(a)
	m.effortIdx = 0
	if !ms.SupportsReasoningEffort || len(ms.Efforts) == 0 {
		return
	}
	target := prefer
	if target == "" {
		target = ms.DefaultEffort
	}
	if i := slices.Index(ms.Efforts, target); i >= 0 {
		m.effortIdx = i
	}
}

func (m *newSessionModal) rows(a *app) ([]newSessionField, []modalRow) {
	if len(a.agents.data) == 0 {
		return nil, nil
	}
	if !m.touched {
		m.applyProjectDefaults(a)
	}
	ps := m.projects(a)
	projName := wire.DefaultProjectName
	if m.projectIdx < len(ps) {
		projName = ps[m.projectIdx].Name
	}
	ag := m.currentAgent(a)
	ms := m.currentModel(a)
	modelVal := formatModelOptionLabel(ag, ms)
	if m.modelIdx == len(ag.Models) {
		if v := strings.TrimSpace(m.customModel); v != "" {
			modelVal = "custom: " + v + " (Enter to edit)"
		} else {
			modelVal = "Custom model ID… (Enter to type)"
		}
	}
	fields := []newSessionField{nsProject, nsHarness, nsModel}
	rows := []modalRow{
		{label: "Project", value: "◂ " + projName + " ▸"},
		{label: "Harness", value: "◂ " + ag.Label + " (" + ag.ID + ") ▸"},
		{label: "Model", value: "◂ " + modelVal + " ▸"},
	}
	if ms.SupportsReasoningEffort && len(ms.Efforts) > 0 {
		effortVal := string(ms.Efforts[min(m.effortIdx, len(ms.Efforts)-1)])
		fields = append(fields, nsEffort)
		rows = append(rows, modalRow{label: "Effort", value: "◂ " + effortVal + " ▸"})
	}
	if ag.ID == "codex" {
		fm := "off"
		if m.fastMode {
			fm = "on (fast tier)"
		}
		fields = append(fields, nsFast)
		rows = append(rows, modalRow{label: "Fast mode", value: "◂ " + fm + " ▸"})
	}
	nameVal := strings.TrimSpace(m.name)
	if nameVal == "" {
		nameVal = "(auto-generated)"
	}
	promptVal := strings.TrimSpace(m.promptText)
	if promptVal == "" {
		promptVal = "(optional)"
	}
	var repNames []string
	for k, v := range m.selectedRep {
		if v {
			repNames = append(repNames, k)
		}
	}
	sort.Strings(repNames)
	reposVal := "none (Enter to pick)"
	if a.repos.loading {
		if len(repNames) > 0 {
			reposVal = strings.Join(repNames, ", ") + " · " + Spinner[a.frame%len(Spinner)] + " loading repos…"
		} else {
			reposVal = Spinner[a.frame%len(Spinner)] + " loading repositories…"
		}
	} else if len(repNames) > 0 {
		reposVal = strings.Join(repNames, ", ") + " (Enter to pick)"
	}
	fields = append(fields, nsName, nsRepos, nsPrompt, nsSubmit)
	rows = append(rows,
		modalRow{label: "Name", value: nameVal},
		modalRow{label: "Repos", value: reposVal},
		modalRow{label: "Prompt", value: promptVal},
		modalRow{label: "[ Create session ]", accent: true},
	)
	return fields, rows
}

func (m *newSessionModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if cm, ok := msg.(sessionCreatedMsg); ok {
		if cm.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
		if cm.err != nil {
			m.errMsg = cm.err.Error()
		}
		return nil
	}
	if cmd, handled := m.pr.update(a, msg, m.busy != ""); handled {
		return cmd
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	ks := k.String()
	if ks == "esc" {
		a.popModal()
		return nil
	}
	if m.busy != "" {
		return nil
	}
	fields, _ := m.rows(a)
	if len(fields) == 0 {
		return nil
	}
	if ks == "tab" {
		if m.nav.sel < len(fields)-1 {
			m.nav.sel++
		}
		return nil
	}
	if m.nav.key(ks, len(fields)) {
		return nil
	}
	m.nav.clamp(len(fields))
	field := fields[m.nav.sel]

	cycle := func(dir int) {
		ag := m.currentAgent(a)
		ms := m.currentModel(a)
		switch field {
		case nsProject:
			if ps := m.projects(a); len(ps) > 0 {
				m.touched = true
				m.projectIdx = (m.projectIdx + dir + len(ps)) % len(ps)
				m.applyProjectDefaults(a)
			}
		case nsHarness:
			if len(a.agents.data) > 0 {
				m.touched = true
				m.agentIdx = (m.agentIdx + dir + len(a.agents.data)) % len(a.agents.data)
				m.modelIdx = 0
				if a.agents.data[m.agentIdx].ID != "codex" {
					m.fastMode = false
				}
				m.syncEffortDefault(a, "")
			}
		case nsModel:
			m.touched = true
			total := len(ag.Models) + 1
			m.modelIdx = (m.modelIdx + dir + total) % total
			m.syncEffortDefault(a, "")
		case nsEffort:
			if len(ms.Efforts) > 0 {
				m.touched = true
				m.effortIdx = (m.effortIdx + dir + len(ms.Efforts)) % len(ms.Efforts)
			}
		case nsFast:
			m.touched = true
			m.fastMode = !m.fastMode
		}
	}

	switch ks {
	case "left", "h":
		cycle(-1)
	case "right", "l", "space":
		cycle(1)
	case "enter":
		switch field {
		case nsProject, nsHarness, nsEffort, nsFast:
			cycle(1)
		case nsModel:
			ag := m.currentAgent(a)
			if m.modelIdx == len(ag.Models) {
				m.pr.openInput("Custom model ID:", m.customModel, false, false, func(_ *app, v string) tea.Cmd {
					m.touched = true
					m.customModel = v
					return nil
				})
				return nil
			}
			cycle(1)
		case nsName:
			m.pr.openInput("Session name (blank for auto):", m.name, false, false, func(_ *app, v string) tea.Cmd {
				m.name = v
				return nil
			})
		case nsRepos:
			a.pushModal(&newSessionReposModal{parent: m})
			if !a.repos.loaded && !a.repos.loading {
				return a.loadRepos()
			}
		case nsPrompt:
			m.pr.openInput("Initial prompt (optional):", m.promptText, false, true, func(_ *app, v string) tea.Cmd {
				m.promptText = v
				return nil
			})
		case nsSubmit:
			return m.submit(a)
		}
	}
	return nil
}

func (m *newSessionModal) View(a *app, w, h int) []string {
	_, rows := m.rows(a)
	var header []Line
	if m.errMsg != "" {
		header = append(header, Line{S("  ✕ "+singleLinePaste(m.errMsg), SDanger)})
	} else if len(a.agents.data) == 0 && !a.agents.loading && a.agents.err != "" {
		header = append(header, Line{S("  ✕ Failed to load harnesses: "+singleLinePaste(a.agents.err), SDanger)})
	}
	status := m.busy
	if status == "" && a.agents.loading && len(a.agents.data) == 0 {
		status = "Loading harnesses & models…"
	}
	return renderModal(a, "New session", header, status, rows, &m.nav, &m.pr,
		"↑/↓ move · ←/→ cycle · Enter edit/create · Esc cancel", w, h)
}

func (m *newSessionModal) submit(a *app) tea.Cmd {
	ag := m.currentAgent(a)
	ms := m.currentModel(a)
	modelID := ms.ID
	if m.modelIdx == len(ag.Models) {
		modelID = strings.TrimSpace(m.customModel)
		if modelID == "" {
			m.errMsg = "Enter a custom model ID or pick one from the list"
			return nil
		}
	}
	var effort wire.ReasoningEffort
	if ms.SupportsReasoningEffort && len(ms.Efforts) > 0 && m.effortIdx < len(ms.Efforts) {
		effort = ms.Efforts[m.effortIdx]
	}
	ps := m.projects(a)
	projID := wire.DefaultProjectID
	if m.projectIdx < len(ps) {
		projID = ps[m.projectIdx].ProjectID
	}
	var repoReqs []api.RepositoryRequest
	added := map[string]bool{}
	for _, r := range a.repos.data {
		key := strings.ToLower(r.FullName)
		if m.selectedRep[key] && !added[key] {
			added[key] = true
			repoReqs = append(repoReqs, api.RepositoryRequest{SourceID: r.SourceID, Repository: r.FullName})
		}
	}
	if m.projectIdx < len(ps) {
		for _, r := range ps[m.projectIdx].Repositories {
			key := strings.ToLower(r.Repository)
			if m.selectedRep[key] && !added[key] {
				added[key] = true
				repoReqs = append(repoReqs, api.RepositoryRequest{SourceID: r.SourceID, Repository: r.Repository})
			}
		}
	}
	in := api.NewSession{
		Name:            strings.TrimSpace(m.name),
		Agent:           ag.ID,
		Model:           modelID,
		ReasoningEffort: effort,
		FastMode:        ag.ID == "codex" && m.fastMode,
		ProjectID:       projID,
		Repositories:    repoReqs,
	}
	prompt := strings.TrimSpace(m.promptText)
	m.errMsg = ""
	m.busy = "Creating session…"
	m.reqGen = a.nextReqGen()
	gen := m.reqGen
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
		return sessionCreatedMsg{reqGen: gen, session: s, err: err}
	})
}

type newSessionReposModal struct {
	parent *newSessionModal
	nav    listNav
}

func (m *newSessionReposModal) Animating(a *app) bool { return a.repos.loading }

func (m *newSessionReposModal) Update(a *app, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	ks := k.String()
	if ks == "esc" {
		a.popModal()
		return nil
	}
	if a.repos.loading || len(a.repos.data) == 0 {
		return nil
	}
	if m.nav.key(ks, len(a.repos.data)) {
		return nil
	}
	switch ks {
	case "enter", "space", "left", "right", "h", "l":
		m.nav.clamp(len(a.repos.data))
		key := strings.ToLower(a.repos.data[m.nav.sel].FullName)
		m.parent.touched = true
		m.parent.selectedRep[key] = !m.parent.selectedRep[key]
	}
	return nil
}

func (m *newSessionReposModal) View(a *app, w, h int) []string {
	var header []Line
	var status string
	var rows []modalRow
	switch {
	case a.repos.loading:
		status = "Loading GitHub repositories…"
	case a.repos.err != "":
		header = []Line{{S("  ✕ Could not load repositories: "+a.repos.err, SDanger)}}
	case len(a.repos.data) == 0:
		header = []Line{{S("  No GitHub repositories connected. Connect via barad git login.", SFaint)}}
	default:
		for _, r := range a.repos.data {
			mark := "☐ "
			if m.parent.selectedRep[strings.ToLower(r.FullName)] {
				mark = "☑ "
			}
			rows = append(rows, modalRow{label: mark + r.FullName})
		}
	}
	return renderModal(a, "New session · GitHub repositories", header, status, rows, &m.nav, nil,
		"Space/Enter toggle · Esc done", w, h)
}

// ---------------------------------------------------------------- /model overlay

func (a *app) openModelOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	var cmd tea.Cmd
	if len(a.agents.data) == 0 {
		cmd = a.loadAgents()
	}
	a.openModal(&modelModal{})
	return cmd
}

func (a *app) agentSpecFor(id string) wire.AgentSpec {
	for _, ag := range a.agents.data {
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

type modelEntryKind uint8

const (
	meCatalog modelEntryKind = iota
	meCustom
	meEffort
	meFast
)

type modelEntry struct {
	kind modelEntryKind
	spec wire.AgentModelSpec
	row  modalRow
}

type modelModal struct {
	nav    listNav
	pr     promptState
	busy   string
	errMsg string
	reqGen uint64
}

func (m *modelModal) Animating(a *app) bool {
	return m.busy != "" || (a.agents.loading && len(a.agents.data) == 0)
}

func (m *modelModal) entries(a *app) (wire.AgentSpec, []wire.ReasoningEffort, []modelEntry) {
	if a.conv == nil || (a.agents.loading && len(a.agents.data) == 0) {
		return wire.AgentSpec{}, nil, nil
	}
	s := a.conv.session
	ag := a.agentSpecFor(s.HarnessID())
	efforts := effortsForModel(ag, s.Model)
	var out []modelEntry
	inCatalog := false
	for _, ms := range ag.Models {
		if ms.ID == s.Model {
			inCatalog = true
		}
		lbl := formatModelOptionLabel(ag, ms)
		if !strings.EqualFold(ms.ID, "default") && !strings.EqualFold(ms.Label, ms.ID) {
			lbl += " (" + ms.ID + ")"
		}
		val := ""
		if ms.ID == s.Model {
			val = "✓"
		}
		out = append(out, modelEntry{kind: meCatalog, spec: ms, row: modalRow{label: lbl, value: val}})
	}
	customLabel, customVal := "Custom model ID…", ""
	if !inCatalog && s.Model != "" {
		customLabel, customVal = "Custom model ID: "+s.Model, "✓"
	}
	out = append(out, modelEntry{kind: meCustom, row: modalRow{label: customLabel, value: customVal}})
	if len(efforts) > 0 {
		out = append(out, modelEntry{kind: meEffort, row: modalRow{label: "Reasoning effort", value: "◂ " + string(s.ReasoningEffort) + " ▸"}})
	}
	if ag.ID == "codex" {
		fm := "off"
		if s.FastMode {
			fm = "on (fast service tier)"
		}
		out = append(out, modelEntry{kind: meFast, row: modalRow{label: "Codex fast mode", value: "◂ " + fm + " ▸"}})
	}
	return ag, efforts, out
}

func (m *modelModal) save(a *app, modelID string, effort wire.ReasoningEffort, fast bool) tea.Cmd {
	if a.conv == nil {
		return nil
	}
	cur := a.conv.session
	st := api.SettingsOf(cur)
	st.Model = modelID
	st.ReasoningEffort = effort
	st.FastMode = fast
	m.errMsg = ""
	m.busy = "Saving model settings…"
	m.reqGen = a.nextReqGen()
	gen := m.reqGen
	return call(func(ctx context.Context) (*wire.Session, error) {
		return a.api.UpdateSettings(ctx, cur.SessionID, st)
	}, func(updated *wire.Session, err error) tea.Msg {
		return sessionMutatedMsg{reqGen: gen, say: "Updated model settings", session: updated, err: err, relist: true}
	})
}

func (m *modelModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if sm, ok := msg.(sessionMutatedMsg); ok {
		if m.reqGen == 0 || sm.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
		if sm.err != nil {
			m.errMsg = sm.err.Error()
		} else {
			a.closeModal(m)
		}
		return nil
	}
	if cmd, handled := m.pr.update(a, msg, m.busy != ""); handled {
		return cmd
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	ks := k.String()
	if ks == "esc" {
		a.popModal()
		return nil
	}
	if m.busy != "" || a.conv == nil {
		return nil
	}
	ag, efforts, entries := m.entries(a)
	if len(entries) == 0 {
		return nil
	}
	if m.nav.key(ks, len(entries)) {
		return nil
	}
	m.nav.clamp(len(entries))
	e := entries[m.nav.sel]
	cur := a.conv.session

	cycleDir := 0
	switch ks {
	case "left", "h":
		cycleDir = -1
	case "right", "l", "space":
		cycleDir = 1
	}
	if cycleDir != 0 {
		switch e.kind {
		case meEffort:
			i := slices.Index(efforts, cur.ReasoningEffort)
			if i < 0 {
				i = 0
			}
			return m.save(a, cur.Model, efforts[(i+cycleDir+len(efforts))%len(efforts)], cur.FastMode)
		case meFast:
			return m.save(a, cur.Model, cur.ReasoningEffort, !cur.FastMode)
		}
		return nil
	}
	if ks == "enter" {
		switch e.kind {
		case meCatalog:
			if cur.CurrentTurnID != "" && e.spec.ID != cur.Model {
				m.errMsg = "Model cannot be changed while a turn is active (press Esc in chat to stop)"
				return nil
			}
			effort := cur.ReasoningEffort
			if effs := effortsForModel(ag, e.spec.ID); len(effs) > 0 && !slices.Contains(effs, effort) {
				effort = e.spec.DefaultEffort
				if effort == "" {
					effort = effs[0]
				}
			}
			return m.save(a, e.spec.ID, effort, cur.FastMode)
		case meCustom:
			if cur.CurrentTurnID != "" {
				m.errMsg = "Model cannot be changed while a turn is active"
				return nil
			}
			m.pr.openInput("Custom model ID:", "", false, false, func(a *app, v string) tea.Cmd {
				if v == "" || a.conv == nil {
					return nil
				}
				c := a.conv.session
				return m.save(a, v, c.ReasoningEffort, c.FastMode)
			})
		case meEffort:
			i := slices.Index(efforts, cur.ReasoningEffort)
			if i < 0 {
				i = 0
			}
			return m.save(a, cur.Model, efforts[(i+1)%len(efforts)], cur.FastMode)
		case meFast:
			return m.save(a, cur.Model, cur.ReasoningEffort, !cur.FastMode)
		}
	}
	return nil
}

func (m *modelModal) View(a *app, w, h int) []string {
	_, _, entries := m.entries(a)
	rows := make([]modalRow, len(entries))
	for i, e := range entries {
		rows[i] = e.row
	}
	var header []Line
	if a.conv != nil && a.conv.session.CurrentTurnID != "" {
		header = append(header, Line{S("⚠ Turn active — model switching is locked until the turn ends", SWarn)})
	}
	if m.errMsg != "" {
		header = append(header, Line{S("  ✕ "+singleLinePaste(m.errMsg), SDanger)})
	}
	status := m.busy
	if status == "" && a.agents.loading && len(a.agents.data) == 0 {
		status = "Loading models…"
	}
	return renderModal(a, "Model & Reasoning", header, status, rows, &m.nav, &m.pr,
		"↑/↓ move · Enter apply · ←/→ cycle effort/fast · Esc close", w, h)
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
	return sessionutil.DisplayModel(s, a.agents.data)
}
