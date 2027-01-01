package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/herdr"
	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/internal/shell"
	"github.com/barad-io/barad/wire"
)

// RunHerdr dispatches `barad herdr [palette|new|open|shell|run-shell|login|open-popup]`.
// Keeping the Bubble Tea popup palette inside internal/tui leaves internal/herdr
// strictly IPC-only with zero UI framework dependencies.
func RunHerdr(ctx context.Context, client *api.Client, args []string, loginFn func(*api.Client) error) error {
	sub := "palette"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	switch sub {
	case "help", "-h", "--help":
		fmt.Print("usage: barad herdr [palette | new | open SESSION_OR_URL | shell | login | open-popup ENTRYPOINT]\n\n" +
			"  barad herdr palette           floating session picker + contextual actions\n" +
			"  barad herdr new               2-step New Session wizard (project -> harness)\n" +
			"  barad herdr open TARGET       open/focus a Barad session or app.barad.io URL\n" +
			"  barad herdr shell             split a VM shell beside the active Barad pane\n" +
			"  barad herdr login             split a harness sign-in pane for the active session\n" +
			"  barad herdr open-popup ID     open a barad-herdr plugin popup pane by entrypoint\n")
		return nil
	case "open-popup":
		hc, err := herdr.NewClient()
		if err != nil {
			return err
		}
		pluginID := strings.TrimSpace(os.Getenv("HERDR_PLUGIN_ID"))
		if pluginID == "" {
			pluginID = "barad.cloud"
		}
		if !herdr.ValidSessionIDArg(pluginID) {
			return fmt.Errorf("invalid plugin id %q", pluginID)
		}
		entrypoint := "palette"
		if len(rest) > 0 && strings.TrimSpace(rest[0]) != "" {
			entrypoint = strings.TrimSpace(rest[0])
		}
		if !herdr.ValidSessionIDArg(entrypoint) {
			return fmt.Errorf("invalid entrypoint %q", entrypoint)
		}
		return hc.OpenPluginPane(ctx, pluginID, entrypoint)
	}

	hc, err := herdr.NewClient()
	if err != nil {
		return err
	}

	if !client.SignedIn() {
		if (sub == "palette" || sub == "new") && loginFn != nil {
			fmt.Println("You are signed out of Barad. Starting sign-in…")
			if err := loginFn(client); err != nil {
				return err
			}
		} else {
			_ = hc.Notify(ctx, "Barad sign-in required", "Run `barad login` to sign in to Barad.")
			return errors.New("you are signed out; run barad login")
		}
	}

	switch sub {
	case "palette":
		return runHerdrPalette(ctx, client, hc, false)
	case "new":
		return runHerdrPalette(ctx, client, hc, true)
	case "open":
		target := ""
		if len(rest) > 0 {
			target = strings.Join(rest, " ")
		} else {
			pc := herdr.ParsePluginContext(os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"))
			if v := strings.TrimSpace(os.Getenv("HERDR_PLUGIN_CLICKED_URL")); v != "" {
				target = v
			} else {
				target = strings.TrimSpace(pc.ClickedURL)
			}
		}
		return runHerdrOpen(ctx, client, hc, target)
	case "shell":
		dir := "right"
		for i := 0; i < len(rest); i++ {
			if (rest[i] == "--direction" || rest[i] == "-d") && i+1 < len(rest) {
				dir = rest[i+1]
				i++
			}
		}
		return runHerdrShell(ctx, hc, dir)
	case "run-shell":
		sid := strings.TrimSpace(os.Getenv("BARAD_HERDR_SESSION"))
		if sid == "" && len(rest) > 0 {
			sid = strings.TrimSpace(rest[0])
		}
		return runHerdrDirectShell(ctx, client, sid)
	case "login":
		return runHerdrAgentLogin(ctx, client, hc)
	default:
		return fmt.Errorf("unknown herdr command %q; try palette, new, open, shell, or login", sub)
	}
}

func runHerdrOpen(ctx context.Context, client *api.Client, hc *herdr.Client, rawTarget string) error {
	query := herdr.ExtractSessionID(rawTarget)
	if query == "" {
		return errors.New("usage: barad herdr open SESSION_OR_URL")
	}
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	sess, amb, ok := sessionutil.MatchSession(sessions, query)
	if !ok {
		safeQuery := sessionutil.SanitizeLabel(query, "session", 128)
		if len(amb) > 1 {
			names := make([]string, 0, min(len(amb), 4))
			for _, s := range amb[:min(len(amb), 4)] {
				names = append(names, herdr.SessionLabel(s))
			}
			detail := fmt.Sprintf("%d sessions match %q (%s)", len(amb), safeQuery, strings.Join(names, ", "))
			_ = hc.Notify(ctx, "Ambiguous Barad session", detail)
			return errors.New(detail)
		}
		_ = hc.Notify(ctx, "Barad session not found", safeQuery)
		return fmt.Errorf("no Barad session matching %q", safeQuery)
	}
	return herdr.OpenSession(ctx, hc, sess, true)
}

func runHerdrShell(ctx context.Context, hc *herdr.Client, dir string) error {
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	active := herdr.DetectActiveSession(snap, os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"), os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_TAB_ID"))
	if active.SessionID == "" || active.PaneID == "" {
		_ = hc.Notify(ctx, "Barad VM Shell", "Focus a Barad session pane first.")
		return nil
	}
	return herdr.OpenShell(ctx, hc, active.PaneID, active.SessionID, dir)
}

func runHerdrDirectShell(ctx context.Context, client *api.Client, sessionID string) error {
	if sessionID == "" {
		return errors.New("missing Barad session ID for VM shell")
	}
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	sess, _, ok := sessionutil.MatchSession(sessions, sessionID)
	if !ok {
		return fmt.Errorf("no Barad session matching %q", sessionID)
	}
	if err := shell.Wake(ctx, client, sess, os.Stdout); err != nil {
		return err
	}
	_, err = shell.Run(ctx, client, sess.SessionID, os.Stdin, os.Stdout)
	return err
}

func runHerdrAgentLogin(ctx context.Context, client *api.Client, hc *herdr.Client) error {
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	active := herdr.DetectActiveSession(snap, os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"), os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_TAB_ID"))
	if active.SessionID == "" || active.PaneID == "" {
		_ = hc.Notify(ctx, "Barad Harness Sign-in", "Focus a Barad session pane first.")
		return nil
	}
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	sess, _, ok := sessionutil.MatchSession(sessions, active.SessionID)
	if !ok {
		_ = hc.Notify(ctx, "Barad session not found", active.SessionID)
		return fmt.Errorf("no Barad session matching %q", active.SessionID)
	}
	return herdr.OpenAgentLogin(ctx, hc, active.PaneID, sess.SessionID)
}

// ---------------------------------------------------------------- Popup Palette TUI

type paletteMode int

const (
	modeBrowse paletteMode = iota
	modeNewProject
	modeNewAgent
	modeRename
	modeMoveProject
	modeArchiveConfirm
)

type paletteAction int

const (
	palActionSession paletteAction = iota
	palActionNew
	palActionShell
	palActionLogin
	palActionRename
	palActionMove
	palActionShare
	palActionArchive
)

type paletteEntry struct {
	action  paletteAction
	title   string
	meta    string
	search  string
	session wire.Session
}

type paletteOutcome struct {
	action    paletteAction
	session   wire.Session
	projectID string
	agentID   string
	newName   string
}

type paletteModel struct {
	mode      paletteMode
	w, h      int
	queryEd   Editor
	renameEd  Editor
	sel       int
	sessions  []wire.Session
	projects  []wire.Project
	agents    []wire.AgentSpec
	openSIDs  map[string]bool
	active    herdr.ActivePane
	activeS   *wire.Session
	newProjID string
	outcome   *paletteOutcome
	cancelled bool
}

func newPaletteModel(sessions []wire.Session, projects []wire.Project, agents []wire.AgentSpec, openSIDs map[string]bool, active herdr.ActivePane, startNew bool) paletteModel {
	if len(agents) == 0 {
		agents = []wire.AgentSpec{
			{ID: "claude", Label: "Claude Code"},
			{ID: "codex", Label: "Codex"},
			{ID: "grok", Label: "Grok Build"},
			{ID: "agy", Label: "Antigravity"},
			{ID: "copilot", Label: "GitHub Copilot"},
			{ID: "opencode", Label: "OpenCode"},
			{ID: "muse", Label: "Muse Code"},
		}
	}
	projects = sessionutil.OpenProjects(projects)

	activeSessions := make([]wire.Session, 0, len(sessions))
	var activeS *wire.Session
	for _, s := range sessions {
		if sessionutil.IsArchived(s) {
			continue
		}
		activeSessions = append(activeSessions, s)
		if active.SessionID != "" && s.SessionID == active.SessionID {
			cp := s
			activeS = &cp
		}
	}
	sort.Slice(activeSessions, func(i, j int) bool {
		return sessionutil.Activity(activeSessions[i]).After(sessionutil.Activity(activeSessions[j]))
	})

	mode := modeBrowse
	newProjID := wire.DefaultProjectID
	if startNew {
		if len(projects) <= 1 {
			mode = modeNewAgent
			newProjID = projects[0].ProjectID
		} else {
			mode = modeNewProject
		}
	}

	return paletteModel{
		mode:      mode,
		w:         84,
		h:         22,
		queryEd:   Editor{SingleLine: true},
		renameEd:  Editor{SingleLine: true},
		sessions:  activeSessions,
		projects:  projects,
		agents:    agents,
		openSIDs:  openSIDs,
		active:    active,
		activeS:   activeS,
		newProjID: newProjID,
	}
}

func paletteStandingBadge(s wire.Session) (string, lipgloss.Style) {
	switch api.StandingOf(s, s.LatestTerminalTurnID, false).Word {
	case "running":
		return "● Running", SAgent
	case "sign-in":
		return "◆ Sign-in", SWarn
	case "error":
		return "✕ Error", SDanger
	case "waking":
		return "◐ Waking", SWarn
	case "saving":
		return "◐ Saving", SWarn
	case "idle":
		return "○ Idle", SOk
	case "archived":
		return "◌ Archived", SFaint
	default:
		return "◌ Asleep", SFaint
	}
}

func (m paletteModel) entries() []paletteEntry {
	var all []paletteEntry
	if m.activeS != nil && m.activeS.AuthRequired() {
		hid := sessionutil.SanitizeLabel(m.activeS.HarnessID(), "agent", 64)
		all = append(all, paletteEntry{
			action:  palActionLogin,
			title:   "Sign in to " + hid,
			meta:    "action · active session",
			search:  "sign in login auth harness " + hid,
			session: *m.activeS,
		})
	}
	for _, s := range m.sessions {
		pname := herdr.ProjectName(sessionutil.ProjectOf(s), m.projects)
		hid := sessionutil.SanitizeLabel(s.HarnessID(), "agent", 64)
		openTag := ""
		if m.openSIDs[s.SessionID] {
			openTag = " · open"
		}
		badge, _ := paletteStandingBadge(s)
		lbl := herdr.SessionLabel(s)
		all = append(all, paletteEntry{
			action:  palActionSession,
			title:   lbl,
			meta:    fmt.Sprintf("%s · %s · %s%s", badge, pname, hid, openTag),
			search:  strings.ToLower(lbl + " " + pname + " " + hid + " " + s.SessionID),
			session: s,
		})
	}
	all = append(all, paletteEntry{
		action: palActionNew,
		title:  "+ New Session…",
		meta:   "create isolated cloud VM",
		search: "new session create workspace vm",
	})
	if m.activeS != nil {
		s := *m.activeS
		lbl := herdr.SessionLabel(s)
		all = append(all,
			paletteEntry{action: palActionShell, title: "Open VM Shell (split)", meta: "action · " + lbl, search: "shell terminal ssh split vm", session: s},
			paletteEntry{action: palActionRename, title: "Rename session", meta: "action · " + lbl, search: "rename title session", session: s},
			paletteEntry{action: palActionMove, title: "Move to project", meta: "action · " + herdr.ProjectName(sessionutil.ProjectOf(s), m.projects), search: "move project workspace", session: s},
			paletteEntry{action: palActionShare, title: "Share transcript link", meta: "action · publish URL", search: "share link publish transcript url", session: s},
			paletteEntry{action: palActionArchive, title: "Archive session", meta: "action · close & archive", search: "archive close remove session", session: s},
		)
	}

	q := strings.ToLower(strings.TrimSpace(m.queryEd.Value()))
	if q == "" {
		return all
	}
	terms := strings.Fields(q)
	var filtered []paletteEntry
	for _, e := range all {
		hay := strings.ToLower(e.title + " " + e.search)
		ok := true
		for _, term := range terms {
			if !strings.Contains(hay, term) {
				ok = false
				break
			}
		}
		if ok {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

func (m paletteModel) Init() tea.Cmd { return nil }

func (m paletteModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.w = msg.Width
		}
		if msg.Height > 0 {
			m.h = msg.Height
		}
	case tea.PasteMsg:
		if strings.TrimSpace(sessionutil.SanitizeText(msg.Content)) == "" {
			return m, nil
		}
		switch m.mode {
		case modeBrowse:
			m.queryEd.Insert(msg.Content)
			m.sel = 0
		case modeRename:
			m.renameEd.Insert(msg.Content)
		}
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m paletteModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		m.cancelled = true
		return m, tea.Quit
	}
	switch m.mode {
	case modeBrowse:
		entries := m.entries()
		switch key {
		case "esc":
			if m.queryEd.Value() != "" {
				m.queryEd.Reset()
				m.sel = 0
				return m, nil
			}
			m.cancelled = true
			return m, tea.Quit
		case "up", "ctrl+p":
			if m.sel > 0 {
				m.sel--
			}
		case "down", "ctrl+n":
			if m.sel < len(entries)-1 {
				m.sel++
			}
		case "enter":
			if len(entries) == 0 || m.sel >= len(entries) {
				return m, nil
			}
			chosen := entries[m.sel]
			switch chosen.action {
			case palActionNew:
				m.sel = 0
				if len(m.projects) <= 1 {
					m.newProjID = m.projects[0].ProjectID
					m.mode = modeNewAgent
				} else {
					m.mode = modeNewProject
				}
			case palActionRename:
				m.renameEd.Set(sessionutil.SanitizeLine(chosen.session.Name, 128))
				m.mode = modeRename
			case palActionMove:
				m.sel = 0
				m.mode = modeMoveProject
			case palActionArchive:
				m.mode = modeArchiveConfirm
			default:
				m.outcome = &paletteOutcome{action: chosen.action, session: chosen.session}
				return m, tea.Quit
			}
		default:
			prev := m.queryEd.Value()
			m.queryEd.Key(msg, max(20, m.w-8))
			if m.queryEd.Value() != prev {
				m.sel = 0
			}
		}

	case modeNewProject, modeNewAgent, modeMoveProject:
		list := m.listMode()
		switch key {
		case "esc":
			list.onBack(&m)
			m.sel = 0
		case "up", "k", "ctrl+p":
			if m.sel > 0 {
				m.sel--
			}
		case "down", "j", "ctrl+n":
			if m.sel < len(list.items)-1 {
				m.sel++
			}
		case "enter":
			if m.sel < len(list.items) && list.onSelect(&m, m.sel) {
				return m, tea.Quit
			}
		}

	case modeRename:
		switch key {
		case "esc":
			m.mode = modeBrowse
			m.sel = 0
		default:
			if m.renameEd.Key(msg, max(20, m.w-12)) {
				if name := sessionutil.SanitizeLine(m.renameEd.Value(), 128); name != "" && m.activeS != nil {
					m.outcome = &paletteOutcome{action: palActionRename, session: *m.activeS, newName: name}
					return m, tea.Quit
				}
			}
		}

	case modeArchiveConfirm:
		switch strings.ToLower(key) {
		case "y", "enter":
			if m.activeS != nil {
				m.outcome = &paletteOutcome{action: palActionArchive, session: *m.activeS}
				return m, tea.Quit
			}
		case "n", "esc":
			m.mode = modeBrowse
			m.sel = 0
		}
	}
	return m, nil
}

type palListItem struct{ label, meta string }
type palListSpec struct {
	title    string
	hint     string
	items    []palListItem
	onBack   func(*paletteModel)
	onSelect func(*paletteModel, int) bool
}

func (m paletteModel) listMode() palListSpec {
	projectItems := func(meta string) []palListItem {
		out := make([]palListItem, len(m.projects))
		for i, p := range m.projects {
			out[i] = palListItem{label: sessionutil.SanitizeLabel(p.Name, "Default", 128), meta: meta}
		}
		return out
	}
	switch m.mode {
	case modeNewProject:
		return palListSpec{
			title:  "New Barad Session · Step 1/2: Project",
			hint:   "↑/↓ move · Enter next · Esc back",
			items:  projectItems("workspace"),
			onBack: func(pm *paletteModel) { pm.mode = modeBrowse },
			onSelect: func(pm *paletteModel, i int) bool {
				pm.newProjID = pm.projects[i].ProjectID
				pm.sel = 0
				pm.mode = modeNewAgent
				return false
			},
		}
	case modeNewAgent:
		items := make([]palListItem, len(m.agents))
		for i, a := range m.agents {
			items[i] = palListItem{label: sessionutil.SanitizeLabel(a.Label, a.ID, 128), meta: sessionutil.SanitizeLabel(a.ID, "agent", 64)}
		}
		return palListSpec{
			title: "New Barad Session · Harness (" + herdr.ProjectName(m.newProjID, m.projects) + ")",
			hint:  "↑/↓ move · Enter create · Esc back",
			items: items,
			onBack: func(pm *paletteModel) {
				if len(pm.projects) > 1 {
					pm.mode = modeNewProject
				} else {
					pm.mode = modeBrowse
				}
			},
			onSelect: func(pm *paletteModel, i int) bool {
				pm.outcome = &paletteOutcome{action: palActionNew, projectID: pm.newProjID, agentID: pm.agents[i].ID}
				return true
			},
		}
	default:
		return palListSpec{
			title:  "Move Session to Project",
			hint:   "↑/↓ move · Enter move · Esc back",
			items:  projectItems("project"),
			onBack: func(pm *paletteModel) { pm.mode = modeBrowse },
			onSelect: func(pm *paletteModel, i int) bool {
				if pm.activeS == nil {
					return false
				}
				pm.outcome = &paletteOutcome{action: palActionMove, session: *pm.activeS, projectID: pm.projects[i].ProjectID}
				return true
			},
		}
	}
}

func paletteRow(title, meta string, titleStyle, metaStyle lipgloss.Style, width int, selected bool) string {
	pointer := S("  ", SText)
	if selected {
		pointer = S("▸ ", SAccent)
		titleStyle = titleStyle.Bold(true)
	}
	maxMeta := max(12, width/2)
	metaStr := ansi.Truncate(meta, maxMeta, "…")
	maxTitle := max(10, width-2-ansi.StringWidth(metaStr)-3)
	titleStr := ansi.Truncate(title, maxTitle, "…")
	row := spread(Line{pointer, S(titleStr, titleStyle)}, Line{S(metaStr, metaStyle)}, width)
	if selected {
		row = highlightLine(row, SelBg, width)
	}
	return row.Paint(nil, width)
}

func paletteRule(title string, width int) string {
	prefix := "── "
	head := title + " "
	rem := max(4, width-ansi.StringWidth(prefix)-ansi.StringWidth(head))
	return Line{S(prefix, Fg(BorderDefault)), S(head, SAccent), S(strings.Repeat("─", rem), Fg(BorderDefault))}.Paint(nil, 0)
}

func (m paletteModel) View() tea.View {
	var b strings.Builder
	width := max(44, m.w-4)
	maxRows := max(5, m.h-7)
	pad := "  "

	b.WriteString("\n")
	switch m.mode {
	case modeBrowse:
		b.WriteString(pad + paletteRule("Barad · Sessions & Actions", width) + "\n\n")
		ed := m.queryEd.Lines(max(12, width-2), 1, SText, "Filter sessions or actions…", true)
		b.WriteString(pad + append(Line{S("/ ", SAccent)}, ed[0]...).Paint(nil, 0) + "\n\n")
		entries := m.entries()
		if len(entries) == 0 {
			b.WriteString(pad + Line{S("  No matching sessions or actions.", SFaint)}.Paint(nil, 0) + "\n")
		} else {
			start, end := visibleWindow(len(entries), m.sel, maxRows)
			for i := start; i < end; i++ {
				e := entries[i]
				tStyle, mStyle := SText, SMuted
				switch e.action {
				case palActionNew:
					tStyle, mStyle = SAccent, SFaint
				case palActionSession:
					_, mStyle = paletteStandingBadge(e.session)
				}
				b.WriteString(pad + paletteRow(e.title, e.meta, tStyle, mStyle, width, i == m.sel) + "\n")
			}
		}
		b.WriteString("\n" + pad + Line{S("↑/↓ move · Enter select · Esc close", SFaint)}.Paint(nil, 0))

	case modeNewProject, modeNewAgent, modeMoveProject:
		list := m.listMode()
		b.WriteString(pad + paletteRule(list.title, width) + "\n\n")
		start, end := visibleWindow(len(list.items), m.sel, maxRows)
		for i := start; i < end; i++ {
			b.WriteString(pad + paletteRow(list.items[i].label, list.items[i].meta, SText, SMuted, width, i == m.sel) + "\n")
		}
		b.WriteString("\n" + pad + Line{S(list.hint, SFaint)}.Paint(nil, 0))

	case modeRename:
		b.WriteString(pad + paletteRule("Rename Session", width) + "\n\n")
		ed := m.renameEd.Lines(max(12, width-6), 1, SText, "", true)
		b.WriteString(pad + append(Line{S("Name: ", SFaint)}, ed[0]...).Paint(nil, 0) + "\n\n")
		b.WriteString(pad + Line{S("Enter save · Esc cancel", SFaint)}.Paint(nil, 0))

	case modeArchiveConfirm:
		name := ""
		if m.activeS != nil {
			name = herdr.SessionLabel(*m.activeS)
		}
		b.WriteString(pad + paletteRule("Archive Session", width) + "\n\n")
		b.WriteString(pad + Line{S(fmt.Sprintf("Archive %q and close its Herdr tab?", name), SText)}.Paint(nil, 0) + "\n\n")
		b.WriteString(pad + Line{S("y / Enter confirm · n / Esc cancel", SFaint)}.Paint(nil, 0))
	}

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

func visibleWindow(total, sel, maxRows int) (int, int) {
	if total <= 0 {
		return 0, 0
	}
	start := 0
	if sel >= maxRows {
		start = sel - maxRows + 1
	}
	return start, min(total, start+maxRows)
}

func runHerdrPalette(ctx context.Context, client *api.Client, hc *herdr.Client, startNew bool) error {
	p := prefs.Load()
	applyTheme(resolveTheme(p.Theme, nil))

	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	projects, _ := client.Projects(ctx)
	var agents []wire.AgentSpec
	if cat, err := client.Agents(ctx); err == nil && cat != nil {
		agents = cat.Agents
	}
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	openSIDs := map[string]bool{}
	for _, pane := range snap.Panes {
		if sid := strings.TrimSpace(pane.Tokens["barad_session_id"]); sid != "" {
			openSIDs[sid] = true
		}
	}
	active := herdr.DetectActiveSession(snap, os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"), os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_TAB_ID"))

	model := newPaletteModel(sessions, projects, agents, openSIDs, active, startNew)
	finalModel, err := tea.NewProgram(model).Run()
	if err != nil {
		return err
	}
	res, ok := finalModel.(paletteModel)
	if !ok || res.cancelled || res.outcome == nil {
		return nil
	}
	return executeHerdrOutcome(ctx, client, hc, res.outcome, active)
}

func executeHerdrOutcome(ctx context.Context, client *api.Client, hc *herdr.Client, out *paletteOutcome, active herdr.ActivePane) error {
	switch out.action {
	case palActionSession:
		return herdr.OpenSession(ctx, hc, out.session, true)
	case palActionNew:
		created, err := client.CreateSession(ctx, api.NewSession{Agent: out.agentID, ProjectID: out.projectID})
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Could not create session: "+err.Error())
			return err
		}
		return herdr.OpenSession(ctx, hc, *created, true)
	case palActionShell:
		if active.PaneID == "" {
			return nil
		}
		return herdr.OpenShell(ctx, hc, active.PaneID, out.session.SessionID, "right")
	case palActionLogin:
		if active.PaneID == "" {
			return nil
		}
		return herdr.OpenAgentLogin(ctx, hc, active.PaneID, out.session.SessionID)
	case palActionRename:
		settings := api.SettingsOf(out.session)
		settings.Name = out.newName
		updated, err := client.UpdateSettings(ctx, out.session.SessionID, settings)
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Rename failed: "+err.Error())
			return err
		}
		if active.WorkspaceID != "" {
			_ = hc.RenameWorkspace(ctx, active.WorkspaceID, herdr.SpaceLabel(*updated))
		}
		_ = hc.Notify(ctx, "Barad", "Renamed session to "+herdr.SessionLabel(*updated))
		return nil
	case palActionMove:
		moved, err := client.MoveSession(ctx, out.session.SessionID, out.projectID)
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Move failed: "+err.Error())
			return err
		}
		return herdr.OpenSession(ctx, hc, *moved, true)
	case palActionShare:
		shared, err := client.Share(ctx, out.session.SessionID)
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Share failed: "+err.Error())
			return err
		}
		_ = hc.Notify(ctx, "Barad transcript shared", shared.URL)
		return nil
	case palActionArchive:
		if _, err := client.Archive(ctx, out.session.SessionID); err != nil {
			_ = hc.Notify(ctx, "Barad", "Archive failed: "+err.Error())
			return err
		}
		if active.WorkspaceID != "" {
			_ = hc.CloseWorkspace(ctx, active.WorkspaceID)
		}
		_ = hc.Notify(ctx, "Barad", "Archived "+herdr.SessionLabel(out.session))
		return nil
	}
	return nil
}
