package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
)

// slashCmd defines one interactive slash command available from the composer.
type slashCmd struct {
	name    string
	aliases []string
	hint    string
	run     func(a *app, arg string) tea.Cmd
}

var slashCommands = []slashCmd{
	{name: "/sessions", aliases: []string{"/s"}, hint: "Fuzzy session picker (Ctrl+P)", run: func(a *app, arg string) tea.Cmd { return a.openPicker(arg) }},
	{name: "/new", aliases: []string{"/n"}, hint: "Create a new session", run: func(a *app, arg string) tea.Cmd { return a.openNewSession(arg) }},
	{name: "/model", aliases: []string{"/m"}, hint: "Switch model, reasoning effort, or fast mode", run: func(a *app, _ string) tea.Cmd { return a.openModelOverlay() }},
	{name: "/login", hint: "Sign in to the session's coding agent CLI", run: func(a *app, _ string) tea.Cmd { return a.execLogin() }},
	{name: "/shell", aliases: []string{"/sh"}, hint: "Open interactive shell in workspace VM", run: func(a *app, _ string) tea.Cmd { return a.execShell() }},
	{name: "/tunnel", hint: "Forward workspace loopback ports locally (/tunnel 3000)", run: func(a *app, arg string) tea.Cmd { return a.handleTunnelCommand(arg) }},
	{name: "/settings", hint: "Rename, project, repos, env vars, wake, share, archive", run: func(a *app, _ string) tea.Cmd { return a.openSettingsOverlay() }},
	{name: "/files", aliases: []string{"/f"}, hint: "Browse /workspace files and preview", run: func(a *app, arg string) tea.Cmd { return a.openFilesOverlay(arg) }},
	{name: "/tools", hint: "Inspect full tool diffs/outputs & load older history", run: func(a *app, _ string) tea.Cmd { return a.openToolsOverlay() }},
	{name: "/projects", hint: "Manage projects and default harness settings", run: func(a *app, _ string) tea.Cmd { return a.openProjectsOverlay() }},
	{name: "/usage", hint: "Token and workspace compute usage (7/30/90d)", run: func(a *app, _ string) tea.Cmd { return a.openUsageOverlay() }},
	{name: "/billing", hint: "Credits balance, history, terms, buy credits", run: func(a *app, _ string) tea.Cmd { return a.openBillingOverlay() }},
	{name: "/account", hint: "Account, GitHub, git identity, theme & keybindings", run: func(a *app, _ string) tea.Cmd { return a.openAccountOverlay() }},
	{name: "/continue", hint: "Continue a legacy read-only session into v2", run: func(a *app, _ string) tea.Cmd { return a.continueCurrentSession() }},
	{name: "/open", hint: "Open latest screenshot or attached image URL", run: func(a *app, _ string) tea.Cmd { return a.openLatestMedia() }},
	{name: "/edit", aliases: []string{"/e"}, hint: "Open prompt in $EDITOR (Ctrl+G)", run: func(a *app, _ string) tea.Cmd { return a.execExternalEditor() }},
	{name: "/pop", aliases: []string{"/unqueue"}, hint: "Pop latest queued prompt to composer (Alt+↑)", run: func(a *app, _ string) tea.Cmd { return a.popQueuedPrompt("") }},
	{name: "/queue", hint: "Inspect or pop queued prompts", run: func(a *app, _ string) tea.Cmd { return a.openQueueOverlay() }},
	{name: "/stop", hint: "Stop the active turn gracefully", run: func(a *app, _ string) tea.Cmd { return a.cancelTurn() }},
	{name: "/quit", aliases: []string{"/exit", "/q"}, hint: "Exit barad", run: func(a *app, _ string) tea.Cmd { return a.quit() }},
}

func isSessionSwitchCommand(name string) bool {
	return name == "/sessions" || name == "/s" || name == "/new" || name == "/n"
}

// slashMatches returns commands matching a composer prefix like "/mo" or "/",
// ranked exact (name/alias) -> prefix (name/alias) -> fuzzy so short aliases
// like /n, /e, /q always select /new, /edit, /quit first.
func slashMatches(input string, singleSession bool) []slashCmd {
	if !strings.HasPrefix(input, "/") || strings.ContainsAny(input, " \n\t") {
		return nil
	}
	q := strings.ToLower(input)
	qTrim := strings.TrimPrefix(q, "/")
	var exact, prefix, fuzzy []slashCmd
	for _, cmd := range slashCommands {
		if singleSession && isSessionSwitchCommand(cmd.name) {
			continue
		}
		tier := -1
		if cmd.name == q {
			tier = 0
		} else {
			for _, al := range cmd.aliases {
				if al == q {
					tier = 0
					break
				}
			}
		}
		if tier < 0 {
			if strings.HasPrefix(cmd.name, q) {
				tier = 1
			} else {
				for _, al := range cmd.aliases {
					if strings.HasPrefix(al, q) {
						tier = 1
						break
					}
				}
			}
		}
		if tier < 0 && Fuzzy(qTrim, strings.TrimPrefix(cmd.name, "/")) {
			tier = 2
		}
		switch tier {
		case 0:
			exact = append(exact, cmd)
		case 1:
			prefix = append(prefix, cmd)
		case 2:
			fuzzy = append(fuzzy, cmd)
		}
	}
	out := make([]slashCmd, 0, len(exact)+len(prefix)+len(fuzzy))
	out = append(out, exact...)
	out = append(out, prefix...)
	out = append(out, fuzzy...)
	return out
}

// runSlash executes a submitted "/cmd [arg]" line if it matches a known command.
func (a *app) runSlash(raw string) (tea.Cmd, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "/") {
		return nil, false
	}
	name, arg, _ := strings.Cut(trimmed, " ")
	name = strings.ToLower(name)
	if a.opts.SingleSession && isSessionSwitchCommand(name) {
		a.comp.Reset()
		a.compSel = 0
		a.flash("Single-session mode — switch or create sessions from your terminal", false)
		return nil, true
	}
	for _, cmd := range slashCommands {
		if cmd.name == name {
			a.comp.Reset()
			a.compSel = 0
			return cmd.run(a, strings.TrimSpace(arg)), true
		}
		for _, al := range cmd.aliases {
			if al == name {
				a.comp.Reset()
				a.compSel = 0
				return cmd.run(a, strings.TrimSpace(arg)), true
			}
		}
	}
	// If single unambiguous prefix match and no arg, run it.
	if arg == "" {
		if m := slashMatches(name, a.opts.SingleSession); len(m) == 1 {
			a.comp.Reset()
			a.compSel = 0
			return m[0].run(a, ""), true
		}
	}
	a.flash("Unknown command "+name+" — type / to see commands", true)
	return nil, true
}

// atToken finds an active "@prefix" token right before the cursor in the composer.
func atToken(e *Editor) (start int, prefix string, ok bool) {
	if e.Pos == 0 || e.Pos > len(e.Text) {
		return 0, "", false
	}
	i := e.Pos - 1
	for i >= 0 && e.Text[i] != ' ' && e.Text[i] != '\n' && e.Text[i] != '\t' {
		if e.Text[i] == '@' {
			if i == 0 || e.Text[i-1] == ' ' || e.Text[i-1] == '\n' || e.Text[i-1] == '\t' {
				return i, string(e.Text[i+1 : e.Pos]), true
			}
			return 0, "", false
		}
		i--
	}
	return 0, "", false
}

// completionItems returns the current inline completion popup rows (either /cmd or @file).
type completionItem struct {
	label string
	hint  string
	apply func(a *app) tea.Cmd
}

func (a *app) completions() []completionItem {
	val := a.comp.Value()
	if matches := slashMatches(val, a.opts.SingleSession); len(matches) > 0 {
		out := make([]completionItem, 0, min(len(matches), 8))
		for _, cmd := range matches {
			c := cmd
			out = append(out, completionItem{
				label: c.name,
				hint:  c.hint,
				apply: func(a *app) tea.Cmd {
					a.comp.Reset()
					a.resetHistory()
					a.compSel = 0
					return c.run(a, "")
				},
			})
			if len(out) >= 8 {
				break
			}
		}
		return out
	}
	if start, prefix, ok := atToken(&a.comp); ok {
		files := a.atMatches(prefix)
		out := make([]completionItem, 0, len(files))
		for _, f := range files {
			p := f
			isDir := strings.HasSuffix(p, "/")
			hint := "workspace"
			if isDir {
				hint = "dir"
			}
			out = append(out, completionItem{
				label: "@" + p,
				hint:  hint,
				apply: func(a *app) tea.Cmd {
					before := append([]rune{}, a.comp.Text[:start]...)
					suffix := " "
					if isDir {
						// Keep cursor right after "/" so Tab drills into subdirectories.
						suffix = ""
					}
					ins := []rune("@" + p + suffix)
					after := a.comp.Text[a.comp.Pos:]
					a.comp.Text = append(before, append(ins, after...)...)
					a.comp.Pos = start + len(ins)
					a.resetHistory()
					a.compSel = 0
					if isDir {
						return a.maybeFetchAtDir()
					}
					return nil
				},
			})
		}
		return out
	}
	return nil
}

func bgTaskLabel(n int) string {
	if n == 1 {
		return "1 background task running"
	}
	return fmt.Sprintf("%d background tasks running", n)
}

func bgTaskShort(n int) string {
	if n == 1 {
		return "1 bg task"
	}
	return fmt.Sprintf("%d bg tasks", n)
}

func bgTasksDetail(tasks []string, count int) string {
	var labels []string
	for _, raw := range tasks {
		if s := strings.TrimSpace(raw); s != "" {
			labels = append(labels, s)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	if len(labels) == 1 {
		if extra := count - 1; extra > 0 {
			return fmt.Sprintf("%s +%d more", labels[0], extra)
		}
		return labels[0]
	}
	shown := labels[0] + ", " + labels[1]
	extra := max(count-2, len(labels)-2)
	if extra > 0 {
		return fmt.Sprintf("%s +%d more", shown, extra)
	}
	return shown
}

// renderBackgroundBanner renders a live activity line when protocol-tracked
// background tasks/subagents are active with no foreground turn running.
func (a *app) renderBackgroundBanner(w int) []Line {
	if a.conv == nil {
		return nil
	}
	s := a.conv.session
	if s.CurrentTurnID != "" || !s.HasBackgroundTasks() {
		return nil
	}
	head := bgTaskLabel(s.ActiveBackgroundTasks)
	detail := bgTasksDetail(s.BackgroundTasks, s.ActiveBackgroundTasks)
	line := Line{S(Spinner[a.frame%len(Spinner)]+" ", SAgent.Bold(true)), S(head, SAgent.Bold(true))}
	if detail != "" {
		if rem := w - line.Width() - 3; rem > 8 {
			line = append(line, S(" · ", SFaint), S(ansi.Truncate(detail, rem, "…"), SMuted))
		}
	}
	return []Line{{}, line}
}

// renderQueuedBanner renders pending prompts held by the server (annotated with
// Steering vs Queued delivery mode) or currently uploading.
func (a *app) renderQueuedBanner(w int) []Line {
	if a.conv == nil {
		return nil
	}
	s := a.conv.session
	var rows []Line
	for i, p := range a.conv.pending {
		first, _, more := strings.Cut(strings.TrimSpace(p.Text), "\n")
		if more {
			first += " …"
		}
		if first == "" && len(p.Media) > 0 {
			first = fmt.Sprintf("[%d attachment(s)]", len(p.Media))
		}
		mode := p.DeliveryMode
		if mode == "" && s.SupportsSteering && s.CurrentTurnID != "" && s.MachineStatus == wire.MachineStatusHydrated && !s.AuthRequired() {
			mode = wire.DeliveryModeSteer
		}
		badge := "Queued · runs after current turn: "
		badgeSt := SAgent
		if s.AuthRequired() {
			badge = "Waiting for sign-in · will run automatically: "
			badgeSt = SWarn
		} else if mode == wire.DeliveryModeSteer {
			badge = "Steering · sending to active turn: "
			badgeSt = SAccent
		} else if s.CurrentTurnID == "" {
			badge = "Queued · starting: "
		}
		suffix := ""
		if i == len(a.conv.pending)-1 && w >= 72 {
			suffix = " · Alt+↑ edit/cancel"
		}
		avail := max(10, w-ansi.StringWidth(badge)-ansi.StringWidth(suffix)-4)
		row := Line{S("↳ ", badgeSt.Bold(true)), S(badge, badgeSt), S(ansi.Truncate(first, avail, "…"), SSec)}
		if suffix != "" {
			row = append(row, S(suffix, SFaint))
		}
		rows = append(rows, row)
	}
	for _, p := range a.conv.sending {
		first, _, _ := strings.Cut(strings.TrimSpace(p.Text), "\n")
		avail := max(10, w-14)
		rows = append(rows, Line{S(Spinner[a.frame%len(Spinner)]+" ", SAccent), S("Sending: ", SMuted), S(ansi.Truncate(first, avail, "…"), SSec)})
	}
	return rows
}

// renderCompletionStrip renders a single-line completion bar (/commands or
// @workspace-files) that replaces the 1-line spacer above the composer divider,
// keeping composer height constant so opening/closing completions never shifts
// the viewport or leaves blank rows below the composer.
func (a *app) renderCompletionStrip(w int) (Line, bool) {
	comps := a.completions()
	if len(comps) == 0 || a.inAltScreen() {
		return nil, false
	}
	sel := min(max(0, a.compSel), len(comps)-1)
	cur := comps[sel]
	out := Line{S("▸ ", SAccent.Bold(true)), S(cur.label, SAccent.Bold(true))}
	if cur.hint != "" {
		rem := w - out.Width() - 2
		if rem > 8 {
			hintW := rem
			if len(comps) > 1 {
				hintW = min(rem, max(16, w/2))
			}
			out = append(out, S(" "+ansi.Truncate(cur.hint, hintW, "…"), SMuted))
		}
	}
	for i := 1; i < len(comps); i++ {
		next := comps[(sel+i)%len(comps)]
		cand := "  " + next.label
		if out.Width()+ansi.StringWidth(cand) > w-12 {
			break
		}
		out = append(out, S(cand, SFaint))
	}
	if len(comps) > 1 && out.Width()+10 <= w {
		out = append(out, S("  (↑/↓ Tab)", SFaint))
	}
	return out, true
}

// renderComposer draws the pinned bottom composer with attachments, multiline
// editor, and thin top divider.
func (a *app) renderComposer(w int) []Line {
	w = max(w, 28)
	var out []Line

	out = append(out, Line{S(strings.Repeat("─", w), Fg(BorderSubtle))})

	// Attachment chips (if any).
	if len(a.attach) > 0 {
		var chips Line
		chips = append(chips, S("  ", SText))
		for i, at := range a.attach {
			if i > 0 {
				chips = append(chips, S("  ", SText))
			}
			chips = append(chips, S("["+attachMark(at.MediaType)+at.Name+"]", SAgent))
		}
		chips = append(chips, S("  (Backspace removes)", SFaint))
		out = append(out, chips)
	}

	placeholder := "Message agent… (/ for commands, @ for files, Ctrl+P sessions)"
	if a.opts.SingleSession {
		placeholder = "Message agent… (/ for commands, @ for files)"
		if w < 62 {
			placeholder = "Message… (/ cmds, @ files)"
		}
	} else if w < 62 {
		placeholder = "Message… (/ cmds, Ctrl+P sessions)"
	}
	if a.conv == nil {
		if a.opts.SingleSession {
			placeholder = "Loading session…"
		} else {
			placeholder = "Select a session with /sessions or /new"
		}
	} else if sessionutil.IsArchived(a.conv.session) {
		if a.opts.SingleSession {
			placeholder = "Archived (read-only) · /continue to fork"
		} else {
			placeholder = "Archived (read-only) · /continue to fork · /sessions to switch"
		}
	} else if !a.conv.session.IsV2() {
		placeholder = "Legacy read-only session · run /continue to continue in v2"
	} else if a.conv.session.CurrentTurnID != "" {
		s := a.conv.session
		canSteer := s.SupportsSteering && !s.AuthRequired() && a.cancelRequestedOn != s.CurrentTurnID
		if canSteer {
			placeholder = "Steer the running turn… (Esc to stop)"
			if w < 62 {
				placeholder = "Steer turn… (Esc stops)"
			}
		} else {
			placeholder = "Queue follow-up message (runs after current turn)… Esc to stop"
			if w < 62 {
				placeholder = "Queue next prompt… (Esc stops)"
			}
		}
	}

	focused := !a.inAltScreen()
	edLines := a.comp.Lines(max(12, w-2), 6, SText, placeholder, focused)
	for i, el := range edLines {
		prefix := S("  ", SText)
		if i == 0 {
			prefix = S("❯ ", SAccent.Bold(true))
		}
		out = append(out, append(Line{prefix}, el...))
	}
	return out
}

// otherSessionsSummary counts non-attached sessions that have unseen updates
// (unread completion/failure, sign-in required, broken VM) or are running.
func (a *app) otherSessionsSummary() (needs, alerts, running int) {
	for _, s := range a.sessions {
		if a.conv != nil && s.SessionID == a.conv.id {
			continue
		}
		if s.AuthRequired() || s.MachineStatus == wire.MachineStatusBroken {
			needs++
			alerts++
			continue
		}
		if s.CurrentTurnID != "" || s.HasBackgroundTasks() || s.MachineStatus == wire.MachineStatusHydrating {
			running++
			continue
		}
		if api.Unread(s, a.prefs.Reviewed[s.SessionID]) {
			needs++
			if s.LatestTerminalTurnStatus == wire.TurnStatusFailed {
				alerts++
			}
		}
	}
	return needs, alerts, running
}

// otherSessionsBadge renders a compact notification segment for the status bar
// when background sessions have unread updates, alerts, or active turns.
func (a *app) otherSessionsBadge(w int) Line {
	if a.opts.SingleSession {
		return nil
	}
	needs, alerts, running := a.otherSessionsSummary()
	var out Line
	if needs > 0 {
		st := SAccent.Bold(true)
		dot := "●"
		if alerts > 0 {
			st = SWarn.Bold(true)
			if alerts == needs {
				dot = "⚠"
			}
		}
		switch {
		case w < 64:
			out = append(out, S(fmt.Sprintf("%s%d", dot, needs), st))
		case alerts > 0 && alerts == needs:
			noun := "alert"
			if alerts > 1 {
				noun = "alerts"
			}
			out = append(out, S(fmt.Sprintf("%s %d %s", dot, alerts, noun), st))
		default:
			out = append(out, S(fmt.Sprintf("%s %d unread", dot, needs), st))
		}
	}
	if running > 0 && ((needs == 0 && w >= 72) || (needs > 0 && w >= 116)) {
		if len(out) > 0 {
			out = append(out, S(" · ", SFaint))
		}
		out = append(out, S(fmt.Sprintf("%d running", running), SMuted))
	}
	return out
}

// renderFooter draws the single thin bottom status line:
//
//	left (this session):  state · session name · harness/model/effort (+fast) · ctx %
//	right (barad-wide):   ● N unread · M running · offline
//
// Adapts gracefully down to narrow Rex/tmux splits (~32 cols).
func (a *app) renderFooter(w int) Line {
	w = max(w, 24)
	if a.toast != "" && a.now.Sub(a.toastAt) < 5*time.Second {
		st := SOk
		if a.toastBad {
			st = SDanger
		}
		return Line{S(ansi.Truncate(a.toast, w, "…"), st)}
	}
	badge := a.otherSessionsBadge(w)
	var right Line
	if tb := a.tunnelBadge(); tb != "" {
		right = append(right, S(tb, SOk))
	}
	if len(badge) > 0 {
		if len(right) > 0 {
			right = append(right, S(" · ", SFaint))
		}
		right = append(right, badge...)
	}
	if !a.online {
		if len(right) > 0 {
			right = append(right, S(" · ", SFaint))
		}
		word := "offline"
		if a.conv == nil {
			word = "connecting…"
		}
		right = append(right, S(word, SWarn))
	} else if a.updateVersion != "" && len(right) == 0 && w >= 96 {
		right = append(right, S("↑ "+a.updateVersion+" · barad update", SWarn))
	}
	if a.conv == nil {
		hint := "/sessions · /new · /quit"
		if a.opts.SingleSession {
			hint = "loading session…"
		}
		left := Line{S("barad", SAccent.Bold(true)), S(" · ", SFaint), S(hint, SFaint)}
		if len(right) > 0 {
			return spread(left, right, w)
		}
		return left
	}

	s := a.conv.session
	stateWord, stateSt := footerState(s, a.conv)

	// Context percentage (Claude, Codex, Antigravity report context_window_tokens).
	ctxStr := ""
	if s.ContextWindowTokens > 0 && s.LatestProviderUsage.ContextTokens > 0 {
		pct := min(100, (s.LatestProviderUsage.ContextTokens*100)/s.ContextWindowTokens)
		ctxStr = fmt.Sprintf("%d%%", pct)
	}

	// Build harness / model / effort (+ fast) string.
	harness := harnessLabel(s.HarnessID())
	modelStr := a.displayModel(s)
	spec := harness + "/" + modelStr
	if s.ReasoningEffort != "" {
		spec += "/" + string(s.ReasoningEffort)
	}
	if s.FastMode {
		spec += " +fast"
	}

	name := sessionTitle(s)
	availLeft := w
	if len(right) > 0 {
		availLeft = max(8, w-right.Width()-2)
	}
	stateHead := Line{S(stateWord, stateSt), S(" · ", SFaint)}
	stateHeadW := stateHead.Width()

	// Narrow mode (< 56 cols): show compact "state · name · harness".
	if w < 56 {
		budget := max(6, availLeft-stateHeadW)
		compact := ansi.Truncate(name, max(6, budget/2), "…") + " · " + harness
		if ctxStr != "" && ansi.StringWidth(compact)+len(" · ")+len(ctxStr) <= budget {
			compact += " · " + ctxStr
		}
		left := append(append(Line{}, stateHead...), S(ansi.Truncate(compact, budget, "…"), SMuted))
		if len(right) > 0 {
			return spread(left, right, w)
		}
		return left
	}

	left := append(Line{}, stateHead...)
	// Allocate remaining space cleanly between session name, spec, and ctx %.
	suffix := " · " + spec
	if ctxStr != "" {
		suffix += " · ctx " + ctxStr
	}
	budget := max(10, availLeft-stateHeadW)
	maxName := budget - ansi.StringWidth(suffix)
	if maxName < 10 {
		// Truncate spec if very long so name still stays readable.
		maxName = min(ansi.StringWidth(name), max(10, budget/3))
		left = append(left, S(ansi.Truncate(name, maxName, "…"), SSec.Bold(true)))
		rem := max(0, budget-(left.Width()-stateHeadW))
		left = append(left, S(ansi.Truncate(suffix, rem, "…"), SFaint))
	} else {
		left = append(left, S(ansi.Truncate(name, maxName, "…"), SSec.Bold(true)))
		left = append(left, S(" · ", SFaint), S(spec, SMuted))
		if ctxStr != "" {
			ctxSt := SFaint
			if s.ContextWindowTokens > 0 && s.LatestProviderUsage.ContextTokens*100/s.ContextWindowTokens >= 80 {
				ctxSt = SWarn
			}
			left = append(left, S(" · ctx "+ctxStr, ctxSt))
		}
	}
	if len(right) > 0 {
		return spread(left, right, w)
	}
	return left
}

func standingStyle(word string, footer bool) lipgloss.Style {
	switch word {
	case "running":
		if footer {
			return SAgent.Bold(true)
		}
		return SAgent
	case "waking", "queued":
		return SAgent
	case "sign-in":
		return SWarn.Bold(true)
	case "saving":
		if footer {
			return SWarn
		}
		return SWarn.Bold(true)
	case "error":
		if footer {
			return SDanger.Bold(true)
		}
		return SDanger
	case "unread":
		return SAccent
	case "idle":
		if footer {
			return SOk
		}
		return SFaint
	default:
		return SFaint
	}
}

func footerState(s wire.Session, c *conversation) (string, lipgloss.Style) {
	if s.CurrentTurnID == "" && s.HasBackgroundTasks() {
		return bgTaskShort(s.ActiveBackgroundTasks), SAgent.Bold(true)
	}
	word := api.StandingOf(s, s.LatestTerminalTurnID, false).Word
	if (word == "idle" || word == "asleep" || word == "saving" || word == "running") && s.CurrentTurnID == "" && !s.HasBackgroundTasks() && (s.PendingTurn || (c != nil && len(c.pending) > 0)) {
		return "queued", standingStyle("queued", true)
	}
	return word, standingStyle(word, true)
}
