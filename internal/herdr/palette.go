package herdr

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
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/internal/shell"
	"github.com/barad-io/barad/wire"
)

// Run dispatches `barad herdr [palette|new|open|shell|login]`.
func Run(ctx context.Context, client *api.Client, args []string, loginFn func(*api.Client) error) error {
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
		hc, err := NewClient()
		if err != nil {
			return err
		}
		pluginID := strings.TrimSpace(os.Getenv("HERDR_PLUGIN_ID"))
		if pluginID == "" {
			pluginID = "barad.cloud"
		}
		if !ValidSessionIDArg(pluginID) {
			return fmt.Errorf("invalid plugin id %q", pluginID)
		}
		entrypoint := "palette"
		if len(rest) > 0 && strings.TrimSpace(rest[0]) != "" {
			entrypoint = strings.TrimSpace(rest[0])
		}
		if !ValidSessionIDArg(entrypoint) {
			return fmt.Errorf("invalid entrypoint %q", entrypoint)
		}
		return hc.OpenPluginPane(ctx, pluginID, entrypoint)
	}

	hc, err := NewClient()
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
		return runPalette(ctx, client, hc, false)
	case "new":
		return runPalette(ctx, client, hc, true)
	case "open":
		target := ""
		if len(rest) > 0 {
			target = strings.Join(rest, " ")
		} else {
			pc := ParsePluginContext(os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"))
			target = firstNonEmpty(os.Getenv("HERDR_PLUGIN_CLICKED_URL"), pc.ClickedURL)
		}
		return runOpen(ctx, client, hc, target)
	case "shell":
		dir := "right"
		for i := 0; i < len(rest); i++ {
			if (rest[i] == "--direction" || rest[i] == "-d") && i+1 < len(rest) {
				dir = rest[i+1]
				i++
			}
		}
		return runShell(ctx, hc, dir)
	case "run-shell":
		sid := strings.TrimSpace(os.Getenv("BARAD_HERDR_SESSION"))
		if sid == "" && len(rest) > 0 {
			sid = strings.TrimSpace(rest[0])
		}
		return runDirectShell(ctx, client, sid)
	case "login":
		return runAgentLogin(ctx, client, hc)
	default:
		return fmt.Errorf("unknown herdr command %q; try palette, new, open, shell, or login", sub)
	}
}

func runOpen(ctx context.Context, client *api.Client, hc *Client, rawTarget string) error {
	query := ExtractSessionID(rawTarget)
	if query == "" {
		return errors.New("usage: barad herdr open SESSION_OR_URL")
	}
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	sess, ok := matchSession(sessions, query)
	if !ok {
		safeQuery := sessionutil.SanitizeLabel(query, "session", 128)
		_ = hc.Notify(ctx, "Barad session not found", safeQuery)
		return fmt.Errorf("no Barad session matching %q", safeQuery)
	}
	return OpenSession(ctx, hc, sess, true)
}

func runShell(ctx context.Context, hc *Client, dir string) error {
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	active := DetectActiveSession(snap, os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"), os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_TAB_ID"))
	if active.SessionID == "" || active.PaneID == "" {
		_ = hc.Notify(ctx, "Barad VM Shell", "Focus a Barad session pane first.")
		return nil
	}
	return OpenShell(ctx, hc, active.PaneID, active.SessionID, dir)
}

func runDirectShell(ctx context.Context, client *api.Client, sessionID string) error {
	if sessionID == "" {
		return errors.New("missing Barad session ID for VM shell")
	}
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	sess, ok := matchSession(sessions, sessionID)
	if !ok {
		return fmt.Errorf("no Barad session matching %q", sessionID)
	}
	if err := shell.Wake(ctx, client, sess, os.Stdout); err != nil {
		return err
	}
	_, err = shell.Run(ctx, client, sess.SessionID, os.Stdin, os.Stdout)
	return err
}

func runAgentLogin(ctx context.Context, client *api.Client, hc *Client) error {
	snap, err := hc.Snapshot(ctx)
	if err != nil {
		return err
	}
	active := DetectActiveSession(snap, os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"), os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_TAB_ID"))
	if active.SessionID == "" || active.PaneID == "" {
		_ = hc.Notify(ctx, "Barad Harness Sign-in", "Focus a Barad session pane first.")
		return nil
	}
	sessions, err := client.Sessions(ctx)
	if err != nil {
		return err
	}
	sess, ok := matchSession(sessions, active.SessionID)
	if !ok {
		_ = hc.Notify(ctx, "Barad session not found", active.SessionID)
		return fmt.Errorf("no Barad session matching %q", active.SessionID)
	}
	return OpenAgentLogin(ctx, hc, active.PaneID, sess.SessionID)
}

func matchSession(sessions []wire.Session, query string) (wire.Session, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return wire.Session{}, false
	}
	for _, s := range sessions {
		if strings.EqualFold(s.SessionID, q) || strings.EqualFold(strings.TrimSpace(s.Name), q) {
			return s, true
		}
	}
	for _, s := range sessions {
		if strings.Contains(strings.ToLower(s.SessionID), q) || strings.Contains(strings.ToLower(s.Name), q) {
			return s, true
		}
	}
	return wire.Session{}, false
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

type entryKind int

const (
	entrySession entryKind = iota
	entryNew
	entryShell
	entryLogin
	entryRename
	entryMove
	entryShare
	entryArchive
)

type paletteEntry struct {
	kind    entryKind
	title   string
	meta    string
	search  string
	session wire.Session
}

type paletteOutcome struct {
	action    entryKind
	session   wire.Session
	projectID string
	agentID   string
	newName   string
}

type paletteModel struct {
	mode      paletteMode
	w, h      int
	query     string
	sel       int
	input     string
	sessions  []wire.Session
	projects  []wire.Project
	agents    []wire.AgentSpec
	openSIDs  map[string]bool
	active    ActivePane
	activeS   *wire.Session
	newProjID string
	outcome   *paletteOutcome
	cancelled bool
}

func newPaletteModel(sessions []wire.Session, projects []wire.Project, agents []wire.AgentSpec, openSIDs map[string]bool, active ActivePane, startNew bool) paletteModel {
	if len(agents) == 0 {
		agents = defaultHerdrAgents()
	}
	projects = sessionutil.OpenProjects(projects)

	// Keep non-archived sessions sorted by most recent activity.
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
	newProjID := defaultProjectID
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
		sessions:  activeSessions,
		projects:  projects,
		agents:    agents,
		openSIDs:  openSIDs,
		active:    active,
		activeS:   activeS,
		newProjID: newProjID,
	}
}

func defaultHerdrAgents() []wire.AgentSpec {
	return []wire.AgentSpec{
		{ID: "claude", Label: "Claude Code"},
		{ID: "codex", Label: "Codex"},
		{ID: "grok", Label: "Grok Build"},
		{ID: "agy", Label: "Antigravity"},
		{ID: "copilot", Label: "GitHub Copilot"},
		{ID: "opencode", Label: "OpenCode"},
		{ID: "muse", Label: "Muse Code"},
	}
}

func sessionStandingBadge(s wire.Session) (string, lipgloss.Style) {
	switch api.StandingOf(s, s.LatestTerminalTurnID, false).Word {
	case "running":
		return "● Running", palRunning
	case "sign-in":
		return "◆ Sign-in", palWarn
	case "error":
		return "✕ Error", palDanger
	case "waking":
		return "◐ Waking", palWarn
	case "saving":
		return "◐ Saving", palWarn
	case "idle":
		return "○ Idle", palIdle
	case "archived":
		return "◌ Archived", palFaint
	default:
		return "◌ Asleep", palFaint
	}
}

func (m paletteModel) entries() []paletteEntry {
	var all []paletteEntry
	if m.activeS != nil && m.activeS.AuthRequired() {
		hid := sanitizeLabel(m.activeS.HarnessID(), "agent")
		all = append(all, paletteEntry{
			kind:    entryLogin,
			title:   "Sign in to " + hid,
			meta:    "action · active session",
			search:  "sign in login auth harness " + hid,
			session: *m.activeS,
		})
	}
	for _, s := range m.sessions {
		pname := projectNameOf(sessionutil.ProjectOf(s), m.projects)
		hid := sanitizeLabel(s.HarnessID(), "agent")
		openTag := ""
		if m.openSIDs[s.SessionID] {
			openTag = " · open"
		}
		badge, _ := sessionStandingBadge(s)
		meta := fmt.Sprintf("%s · %s · %s%s", badge, pname, hid, openTag)
		all = append(all, paletteEntry{
			kind:    entrySession,
			title:   sessionLabel(s),
			meta:    meta,
			search:  strings.ToLower(sessionLabel(s) + " " + pname + " " + hid + " " + s.SessionID),
			session: s,
		})
	}
	all = append(all, paletteEntry{
		kind:   entryNew,
		title:  "+ New Session…",
		meta:   "create isolated cloud VM",
		search: "new session create workspace vm",
	})
	if m.activeS != nil {
		s := *m.activeS
		all = append(all,
			paletteEntry{kind: entryShell, title: "Open VM Shell (split)", meta: "action · " + sessionLabel(s), search: "shell terminal ssh split vm", session: s},
			paletteEntry{kind: entryRename, title: "Rename session", meta: "action · " + sessionLabel(s), search: "rename title session", session: s},
			paletteEntry{kind: entryMove, title: "Move to project", meta: "action · " + projectNameOf(sessionutil.ProjectOf(s), m.projects), search: "move project workspace", session: s},
			paletteEntry{kind: entryShare, title: "Share transcript link", meta: "action · publish URL", search: "share link publish transcript url", session: s},
			paletteEntry{kind: entryArchive, title: "Archive session", meta: "action · close & archive", search: "archive close remove session", session: s},
		)
	}

	q := strings.ToLower(strings.TrimSpace(m.query))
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
		return m, nil
	case tea.PasteMsg:
		clean := sessionutil.SanitizeInput(msg.Content, maxLabelBytes)
		if strings.TrimSpace(clean) == "" {
			return m, nil
		}
		switch m.mode {
		case modeBrowse:
			m.query += clean
			m.sel = 0
		case modeRename:
			m.input += clean
		}
		return m, nil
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
			if m.query != "" {
				m.query = ""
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
		case "backspace":
			if len(m.query) > 0 {
				r := []rune(m.query)
				m.query = string(r[:len(r)-1])
				m.sel = 0
			}
		case "enter":
			if len(entries) == 0 || m.sel >= len(entries) {
				return m, nil
			}
			chosen := entries[m.sel]
			switch chosen.kind {
			case entryNew:
				m.sel = 0
				if len(m.projects) <= 1 {
					m.newProjID = m.projects[0].ProjectID
					m.mode = modeNewAgent
				} else {
					m.mode = modeNewProject
				}
				return m, nil
			case entryRename:
				m.input = sessionutil.CleanLabel(chosen.session.Name, maxLabelBytes)
				m.mode = modeRename
				return m, nil
			case entryMove:
				m.sel = 0
				m.mode = modeMoveProject
				return m, nil
			case entryArchive:
				m.mode = modeArchiveConfirm
				return m, nil
			default:
				m.outcome = &paletteOutcome{action: chosen.kind, session: chosen.session}
				return m, tea.Quit
			}
		default:
			if msg.Text != "" {
				m.query += msg.Text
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
			if m.sel < len(list.items) {
				if quit := list.onSelect(&m, m.sel); quit {
					return m, tea.Quit
				}
			}
		}

	case modeRename:
		switch key {
		case "esc":
			m.mode = modeBrowse
			m.sel = 0
		case "backspace":
			if len(m.input) > 0 {
				r := []rune(m.input)
				m.input = string(r[:len(r)-1])
			}
		case "enter":
			if name := sessionutil.CleanLabel(m.input, maxLabelBytes); name != "" && m.activeS != nil {
				m.outcome = &paletteOutcome{action: entryRename, session: *m.activeS, newName: name}
				return m, tea.Quit
			}
		default:
			if msg.Text != "" {
				m.input += msg.Text
			}
		}

	case modeArchiveConfirm:
		switch strings.ToLower(key) {
		case "y", "enter":
			if m.activeS != nil {
				m.outcome = &paletteOutcome{action: entryArchive, session: *m.activeS}
				return m, tea.Quit
			}
		case "n", "esc":
			m.mode = modeBrowse
			m.sel = 0
		}
	}
	return m, nil
}

var (
	palSelBg   = lipgloss.Color("#242b3d")
	palAccent  = lipgloss.NewStyle().Foreground(lipgloss.Color("#ff5d38")).Bold(true)
	palText    = lipgloss.NewStyle().Foreground(lipgloss.Color("#ece8e0"))
	palMuted   = lipgloss.NewStyle().Foreground(lipgloss.Color("#9aa1ab"))
	palFaint   = lipgloss.NewStyle().Foreground(lipgloss.Color("#6c7685"))
	palRule    = lipgloss.NewStyle().Foreground(lipgloss.Color("#3b4452"))
	palRunning = lipgloss.NewStyle().Foreground(lipgloss.Color("#7aa2f7"))
	palIdle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#9ece6a"))
	palWarn    = lipgloss.NewStyle().Foreground(lipgloss.Color("#e0af68"))
	palDanger  = lipgloss.NewStyle().Foreground(lipgloss.Color("#f7768e"))
	palCursor  = lipgloss.NewStyle().Foreground(lipgloss.Color("#15161e")).Background(lipgloss.Color("#ff5d38"))
)

func renderRuleHeader(title string, width int) string {
	prefix := "── "
	head := title + " "
	rem := max(4, width-ansi.StringWidth(prefix)-ansi.StringWidth(head))
	return palRule.Render(prefix) + palAccent.Render(head) + palRule.Render(strings.Repeat("─", rem))
}

func renderPaletteRow(e paletteEntry, width int, selected bool) string {
	applyBg := func(s lipgloss.Style) lipgloss.Style {
		if selected {
			return s.Background(palSelBg)
		}
		return s
	}

	pointer := "  "
	if selected {
		pointer = applyBg(palAccent).Render("▸ ")
	}

	var metaColor lipgloss.Style
	switch e.kind {
	case entryNew:
		metaColor = palFaint
	case entrySession:
		_, metaColor = sessionStandingBadge(e.session)
	default:
		metaColor = palMuted
	}

	maxMeta := max(12, width/2)
	metaStr := ansi.Truncate(e.meta, maxMeta, "…")
	metaW := ansi.StringWidth(metaStr)
	maxTitle := max(10, width-2-metaW-3)
	titleStr := ansi.Truncate(e.title, maxTitle, "…")
	titleW := ansi.StringWidth(titleStr)
	gap := max(2, width-2-titleW-metaW)

	titleStyle := palText
	if e.kind == entryNew {
		titleStyle = palAccent
	} else if selected {
		titleStyle = palText.Bold(true)
	}
	return pointer +
		applyBg(titleStyle).Render(titleStr) +
		applyBg(palText).Render(strings.Repeat(" ", gap)) +
		applyBg(metaColor).Render(metaStr)
}

func renderSimpleRow(label, meta string, width int, selected bool) string {
	return renderPaletteRow(paletteEntry{kind: entryMove, title: label, meta: meta}, width, selected)
}

type listModeItem struct {
	label, meta string
}

type listModeSpec struct {
	title    string
	hint     string
	items    []listModeItem
	onBack   func(*paletteModel)
	onSelect func(*paletteModel, int) bool
}

func (m paletteModel) listMode() listModeSpec {
	projectItems := func(meta string) []listModeItem {
		out := make([]listModeItem, len(m.projects))
		for i, p := range m.projects {
			out[i] = listModeItem{label: sanitizeLabel(p.Name, "Default"), meta: meta}
		}
		return out
	}
	switch m.mode {
	case modeNewProject:
		return listModeSpec{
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
		items := make([]listModeItem, len(m.agents))
		for i, a := range m.agents {
			items[i] = listModeItem{label: sanitizeLabel(a.Label, a.ID), meta: sanitizeLabel(a.ID, "agent")}
		}
		return listModeSpec{
			title: "New Barad Session · Harness (" + projectNameOf(m.newProjID, m.projects) + ")",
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
				pm.outcome = &paletteOutcome{action: entryNew, projectID: pm.newProjID, agentID: pm.agents[i].ID}
				return true
			},
		}
	default: // modeMoveProject
		return listModeSpec{
			title:  "Move Session to Project",
			hint:   "↑/↓ move · Enter move · Esc back",
			items:  projectItems("project"),
			onBack: func(pm *paletteModel) { pm.mode = modeBrowse },
			onSelect: func(pm *paletteModel, i int) bool {
				if pm.activeS == nil {
					return false
				}
				pm.outcome = &paletteOutcome{action: entryMove, session: *pm.activeS, projectID: pm.projects[i].ProjectID}
				return true
			},
		}
	}
}

func (m paletteModel) View() tea.View {
	var b strings.Builder
	width := max(44, m.w-4)
	maxRows := max(5, m.h-7)
	pad := "  "

	b.WriteString("\n")
	switch m.mode {
	case modeBrowse:
		b.WriteString(pad + renderRuleHeader("Barad · Sessions & Actions", width) + "\n\n")
		prompt := palAccent.Render("/") + " "
		if m.query == "" {
			prompt += palCursor.Render(" ") + palFaint.Render(" Filter sessions or actions…")
		} else {
			prompt += palText.Render(sessionutil.SanitizeInput(m.query, 256)) + palCursor.Render(" ")
		}
		b.WriteString(pad + prompt + "\n\n")
		entries := m.entries()
		if len(entries) == 0 {
			b.WriteString(pad + palFaint.Render("  No matching sessions or actions.") + "\n")
		} else {
			start, end := visibleWindow(len(entries), m.sel, maxRows)
			for i := start; i < end; i++ {
				b.WriteString(pad + renderPaletteRow(entries[i], width, i == m.sel) + "\n")
			}
		}
		b.WriteString("\n" + pad + palFaint.Render("↑/↓ move · Enter select · Esc close"))

	case modeNewProject, modeNewAgent, modeMoveProject:
		list := m.listMode()
		b.WriteString(pad + renderRuleHeader(list.title, width) + "\n\n")
		start, end := visibleWindow(len(list.items), m.sel, maxRows)
		for i := start; i < end; i++ {
			b.WriteString(pad + renderSimpleRow(list.items[i].label, list.items[i].meta, width, i == m.sel) + "\n")
		}
		b.WriteString("\n" + pad + palFaint.Render(list.hint))

	case modeRename:
		b.WriteString(pad + renderRuleHeader("Rename Session", width) + "\n\n")
		safeInput := sessionutil.SanitizeInput(m.input, 256)
		b.WriteString(pad + palFaint.Render("Name: ") + palText.Render(safeInput) + palCursor.Render(" ") + "\n\n")
		b.WriteString(pad + palFaint.Render("Enter save · Esc cancel"))

	case modeArchiveConfirm:
		name := ""
		if m.activeS != nil {
			name = sessionLabel(*m.activeS)
		}
		b.WriteString(pad + renderRuleHeader("Archive Session", width) + "\n\n")
		b.WriteString(pad + palText.Render(fmt.Sprintf("Archive %q and close its Herdr tab?", name)) + "\n\n")
		b.WriteString(pad + palFaint.Render("y / Enter confirm · n / Esc cancel"))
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

func runPalette(ctx context.Context, client *api.Client, hc *Client, startNew bool) error {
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
	for _, p := range snap.Panes {
		if sid := strings.TrimSpace(p.Tokens["barad_session_id"]); sid != "" {
			openSIDs[sid] = true
		}
	}
	active := DetectActiveSession(snap, os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"), os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_TAB_ID"))

	model := newPaletteModel(sessions, projects, agents, openSIDs, active, startNew)
	p := tea.NewProgram(model)
	finalModel, err := p.Run()
	if err != nil {
		return err
	}
	res, ok := finalModel.(paletteModel)
	if !ok || res.cancelled || res.outcome == nil {
		return nil
	}
	return executeOutcome(ctx, client, hc, res.outcome, active)
}

func executeOutcome(ctx context.Context, client *api.Client, hc *Client, out *paletteOutcome, active ActivePane) error {
	switch out.action {
	case entrySession:
		return OpenSession(ctx, hc, out.session, true)
	case entryNew:
		created, err := client.CreateSession(ctx, api.NewSession{
			Agent:     out.agentID,
			ProjectID: out.projectID,
		})
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Could not create session: "+err.Error())
			return err
		}
		return OpenSession(ctx, hc, *created, true)
	case entryShell:
		if active.PaneID == "" {
			return nil
		}
		return OpenShell(ctx, hc, active.PaneID, out.session.SessionID, "right")
	case entryLogin:
		if active.PaneID == "" {
			return nil
		}
		return OpenAgentLogin(ctx, hc, active.PaneID, out.session.SessionID)
	case entryRename:
		settings := api.SettingsOf(out.session)
		settings.Name = out.newName
		updated, err := client.UpdateSettings(ctx, out.session.SessionID, settings)
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Rename failed: "+err.Error())
			return err
		}
		if active.WorkspaceID != "" {
			_ = hc.RenameWorkspace(ctx, active.WorkspaceID, SpaceLabel(*updated))
		}
		_ = hc.Notify(ctx, "Barad", "Renamed session to "+sessionLabel(*updated))
		return nil
	case entryMove:
		moved, err := client.MoveSession(ctx, out.session.SessionID, out.projectID)
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Move failed: "+err.Error())
			return err
		}
		return OpenSession(ctx, hc, *moved, true)
	case entryShare:
		shared, err := client.Share(ctx, out.session.SessionID)
		if err != nil {
			_ = hc.Notify(ctx, "Barad", "Share failed: "+err.Error())
			return err
		}
		_ = hc.Notify(ctx, "Barad transcript shared", shared.URL)
		return nil
	case entryArchive:
		if _, err := client.Archive(ctx, out.session.SessionID); err != nil {
			_ = hc.Notify(ctx, "Barad", "Archive failed: "+err.Error())
			return err
		}
		if active.WorkspaceID != "" {
			_ = hc.CloseWorkspace(ctx, active.WorkspaceID)
		}
		_ = hc.Notify(ctx, "Barad", "Archived "+sessionLabel(out.session))
		return nil
	}
	return nil
}
