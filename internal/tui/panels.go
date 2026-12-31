package tui

import (
	"context"
	"fmt"
	"io"
	"math"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/wire"
)

type overlayKind uint8

const (
	ovNone overlayKind = iota
	ovNewSession
	ovNewSessionRepos
	ovModel
	ovSettings
	ovMoveProject
	ovRepos
	ovEnv
	ovPublications
	ovFiles
	ovTools
	ovProjects
	ovProjectDetail
	ovUsage
	ovBilling
	ovAccount
	ovTunnels
	ovQueuedPrompts
)

// listOverlay is the shared modal for /new, /model, /settings, /files, /tools,
// /projects, /usage, /billing, and /account. It supports selectable rows,
// left/right value cycling, inline text input, confirmation prompts, scrollable
// detail views, and a navigation stack so Esc steps back cleanly.
type listOverlay struct {
	kind       overlayKind
	title      string
	hint       string
	loading    string
	loadingDir string
	items      []listItem
	sel        int
	parent     *listOverlay
	input      *inputPrompt
	confirm    *confirmPrompt
	viewer     *textViewer
	onKey      func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool)
	onReload   func(a *app, what string)
	headerFn   func(a *app, w int) []Line
}

type listItem struct {
	label   string
	value   string
	valueFn func(a *app) string
	danger  bool
	accent  bool
	run     func(a *app) tea.Cmd
	cycle   func(a *app, dir int) tea.Cmd
}

type inputPrompt struct {
	label     string
	editor    Editor
	secret    bool
	multiline bool
	submit    func(a *app, value string) tea.Cmd
}

type confirmPrompt struct {
	question string
	run      func(a *app) tea.Cmd
}

type textViewer struct {
	title  string
	lines  []Line
	scroll int
}

func (o *listOverlay) Title() string {
	if o.viewer != nil {
		return o.viewer.title
	}
	return o.title
}

func (o *listOverlay) push(child *listOverlay) *listOverlay {
	child.parent = o
	return child
}

// refreshListOverlay rebuilds the active listOverlay when it matches kind,
// preserving its parent navigation stack, in-progress prompt/confirm/viewer,
// and clamped selection index.
func (a *app) refreshListOverlay(kind overlayKind, rebuild func(cur *listOverlay) *listOverlay) {
	lo, ok := a.ov.(*listOverlay)
	if !ok || lo.kind != kind {
		return
	}
	next := rebuild(lo)
	if next == nil {
		return
	}
	next.parent = lo.parent
	next.input = lo.input
	next.confirm = lo.confirm
	next.viewer = lo.viewer
	if len(next.items) > 0 {
		next.sel = min(lo.sel, len(next.items)-1)
	} else {
		next.sel = 0
	}
	a.ov = next
}

func (a *app) setOverlayLoading(msg string) {
	if lo, ok := a.ov.(*listOverlay); ok {
		lo.loading = msg
	}
}

func (o *listOverlay) Key(a *app, k tea.KeyPressMsg) tea.Cmd {
	ks := k.String()
	if o.viewer != nil {
		switch ks {
		case "esc", "q", "enter":
			o.viewer = nil
		case "up", "k":
			if o.viewer.scroll > 0 {
				o.viewer.scroll--
			}
		case "down", "j":
			if o.viewer.scroll < max(0, len(o.viewer.lines)-6) {
				o.viewer.scroll++
			}
		case "pgup":
			o.viewer.scroll = max(0, o.viewer.scroll-10)
		case "pgdown":
			o.viewer.scroll = min(max(0, len(o.viewer.lines)-6), o.viewer.scroll+10)
		}
		return nil
	}
	if o.confirm != nil {
		switch ks {
		case "y", "Y", "enter":
			fn := o.confirm.run
			o.confirm = nil
			return fn(a)
		case "n", "N", "esc":
			o.confirm = nil
		}
		return nil
	}
	if o.input != nil {
		switch ks {
		case "esc":
			o.input = nil
		case "enter":
			val := strings.TrimSpace(o.input.editor.Value())
			fn := o.input.submit
			o.input = nil
			return fn(a, val)
		default:
			o.input.editor.Key(k, max(16, a.w-6))
		}
		return nil
	}
	if o.onKey != nil {
		if cmd, handled := o.onKey(a, k); handled {
			return cmd
		}
	}
	switch ks {
	case "esc":
		if o.parent != nil {
			a.ov = o.parent
		} else {
			a.ov = nil
		}
		return nil
	case "up", "k":
		if o.sel > 0 {
			o.sel--
		}
	case "down", "j":
		if o.sel < len(o.items)-1 {
			o.sel++
		}
	case "left", "h", "right", "l", "space":
		if o.sel >= 0 && o.sel < len(o.items) && o.items[o.sel].cycle != nil {
			dir := 1
			if ks == "left" || ks == "h" {
				dir = -1
			}
			return o.items[o.sel].cycle(a, dir)
		}
	case "enter":
		if o.sel >= 0 && o.sel < len(o.items) && o.items[o.sel].run != nil {
			return o.items[o.sel].run(a)
		}
	}
	return nil
}

func (o *listOverlay) View(a *app, w, maxH int) []Line {
	if o.viewer != nil {
		vis := max(4, maxH-1)
		start := min(o.viewer.scroll, max(0, len(o.viewer.lines)-1))
		end := min(len(o.viewer.lines), start+vis)
		out := append([]Line{}, o.viewer.lines[start:end]...)
		foot := fmt.Sprintf("Lines %d–%d of %d · ↑/↓ scroll · Esc back", start+1, end, len(o.viewer.lines))
		out = append(out, Line{S(foot, SFaint)})
		return out
	}
	if o.confirm != nil {
		return []Line{
			{S("⚠ ", SWarn.Bold(true)), S(o.confirm.question, SText.Bold(true))},
			{S("  Press y/Enter to confirm, or n/Esc to cancel", SMuted)},
		}
	}
	if o.input != nil {
		var ed []Line
		if o.input.secret {
			stars := strings.Repeat("•", len(o.input.editor.Text))
			ed = []Line{{S(stars, SText), S(" ", SCursor)}}
		} else {
			ed = o.input.editor.Lines(max(12, w-4), 1, SText, "", true)
		}
		return []Line{
			{S(o.input.label, SMuted)},
			append(Line{S("❯ ", SAccent)}, ed[0]...),
			{S("  Enter save · Esc cancel", SFaint)},
		}
	}

	var out []Line
	if o.headerFn != nil {
		out = append(out, o.headerFn(a, w)...)
	}
	if o.loading != "" {
		out = append(out, Line{S("  "+Spinner[a.frame%len(Spinner)]+" "+o.loading, SMuted)})
	}
	if len(o.items) == 0 {
		if o.headerFn == nil && o.loading == "" {
			out = append(out, Line{S("  (empty)", SFaint)})
		}
	} else {
		listH := max(3, maxH-len(out)-1)
		start := 0
		if o.sel >= listH {
			start = o.sel - listH + 1
		}
		for i := start; i < min(len(o.items), start+listH); i++ {
			it := o.items[i]
			pref := "  "
			st := SSec
			if it.danger {
				st = SDanger
			} else if it.accent {
				st = SAccent
			}
			if i == o.sel {
				pref = "▸ "
				st = st.Bold(true)
				if !it.danger && !it.accent {
					st = SText.Bold(true)
				}
			}
			left := Line{S(pref, SAccent), S(it.label, st)}
			val := it.value
			if it.valueFn != nil {
				val = it.valueFn(a)
			}
			if val != "" {
				valW := max(8, w-left.Width()-3)
				right := Line{S(ansi.Truncate(val, valW, "…"), SFaint)}
				out = append(out, spread(left, right, w))
			} else {
				out = append(out, left)
			}
		}
	}
	if o.hint != "" {
		out = append(out, Line{S("  "+o.hint, SFaint)})
	}
	return out
}

// ---------------------------------------------------------------- /settings

func (a *app) openSettingsOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	s := a.conv.session
	a.ov = a.buildSettingsOverlay(s)
	return tea.Batch(a.loadSessionRepos(s.SessionID), a.loadEnv(api.EnvironmentOwner{Kind: "sessions", ID: s.SessionID}))
}

func (a *app) buildSettingsOverlay(s wire.Session) *listOverlay {
	projName := wire.DefaultProjectName
	for _, p := range a.projects {
		if p.ProjectID == sessionutil.ProjectOf(s) {
			projName = p.Name
			break
		}
	}
	envKey := "sessions/" + s.SessionID

	ov := &listOverlay{
		kind:  ovSettings,
		title: "Session settings · " + sessionTitle(s),
		hint:  "↑/↓ move · Enter select · Esc close",
	}

	if !s.IsV2() {
		ov.items = append(ov.items, listItem{label: "Continue in new v2 session", value: "migrates disk + transcript", run: func(a *app) tea.Cmd {
			a.ov = nil
			return a.continueCurrentSession()
		}})
	}

	ov.items = append(ov.items,
		listItem{label: "Rename session", value: sessionTitle(s), run: func(a *app) tea.Cmd {
			ed := Editor{}
			ed.Insert(s.Name)
			ov.input = &inputPrompt{
				label: "New session name:", editor: ed,
				submit: func(a *app, val string) tea.Cmd {
					if val == "" {
						return nil
					}
					st := api.SettingsOf(s)
					st.Name = val
					return call(func(ctx context.Context) (*wire.Session, error) {
						return a.api.UpdateSettings(ctx, s.SessionID, st)
					}, func(u *wire.Session, err error) tea.Msg {
						return doneMsg{say: "Renamed session", err: err, session: u, relist: true}
					})
				},
			}
			return nil
		}},
		listItem{label: "Move to project", value: projName, run: func(a *app) tea.Cmd {
			a.ov = ov.push(a.buildMoveProjectOverlay(s))
			if !a.projectsLoaded {
				return a.loadProjects()
			}
			return nil
		}},
		listItem{label: "Git repositories", valueFn: func(a *app) string {
			if !a.sessionReposLoaded[s.SessionID] && a.sessionReposLoading[s.SessionID] {
				return Spinner[a.frame%len(Spinner)] + " loading…"
			}
			return fmt.Sprintf("%d connected", len(a.sessionRepos[s.SessionID]))
		}, run: func(a *app) tea.Cmd {
			a.ov = ov.push(a.buildReposOverlay(s))
			var cmds []tea.Cmd
			if !a.reposLoaded {
				cmds = append(cmds, a.loadRepos())
			}
			if !a.sessionReposLoaded[s.SessionID] {
				cmds = append(cmds, a.loadSessionRepos(s.SessionID))
			}
			return tea.Batch(cmds...)
		}},
		listItem{label: "Environment & secrets", valueFn: func(a *app) string {
			if ev := a.envs[envKey]; ev != nil {
				return fmt.Sprintf("%d vars", len(ev.Variables))
			}
			if a.envLoading[envKey] {
				return Spinner[a.frame%len(Spinner)] + " loading…"
			}
			return "—"
		}, run: func(a *app) tea.Cmd {
			owner := api.EnvironmentOwner{Kind: "sessions", ID: s.SessionID}
			a.ov = ov.push(a.buildEnvOverlay(owner, "Session env · "+sessionTitle(s)))
			return a.loadEnv(owner)
		}},
		listItem{label: "Wake workspace VM", value: string(s.MachineStatus), run: func(a *app) tea.Cmd {
			a.ov = nil
			return call(func(ctx context.Context) (struct{}, error) {
				return struct{}{}, a.api.Wake(ctx, s.SessionID)
			}, func(_ struct{}, err error) tea.Msg {
				return doneMsg{say: "Waking workspace…", err: err, resync: true, relist: true}
			})
		}},
		listItem{label: "Published links", value: "share & manage", run: func(a *app) tea.Cmd {
			sub := ov.push(&listOverlay{
				kind:    ovPublications,
				title:   "Published links · " + sessionTitle(s),
				loading: "Loading published links…",
				hint:    "Esc back",
			})
			a.ov = sub
			return a.loadPublications(s.SessionID)
		}},
		listItem{label: "Archive session", value: "erases workspace, keeps transcript", danger: true, run: func(a *app) tea.Cmd {
			ov.confirm = &confirmPrompt{
				question: "Archive " + sessionTitle(s) + "? Workspace disk is erased; transcript stays.",
				run: func(a *app) tea.Cmd {
					a.ov = nil
					return call(func(ctx context.Context) (*wire.Session, error) {
						return a.api.Archive(ctx, s.SessionID)
					}, func(u *wire.Session, err error) tea.Msg {
						return doneMsg{say: "Session archived", err: err, session: u, relist: true}
					})
				},
			}
			return nil
		}},
		listItem{label: "Delete session", value: "permanent", danger: true, run: func(a *app) tea.Cmd {
			ov.confirm = &confirmPrompt{
				question: "Permanently delete " + sessionTitle(s) + " and its transcript?",
				run: func(a *app) tea.Cmd {
					a.ov = nil
					return call(func(ctx context.Context) (struct{}, error) {
						return struct{}{}, a.api.DeleteSession(ctx, s.SessionID)
					}, func(_ struct{}, err error) tea.Msg {
						return doneMsg{say: "Deleting session…", err: err, relist: true, detach: true}
					})
				},
			}
			return nil
		}},
	)
	return ov
}

func (a *app) buildMoveProjectOverlay(s wire.Session) *listOverlay {
	sub := &listOverlay{
		kind:  ovMoveProject,
		title: "Move to project",
		hint:  "Enter move · Esc back",
		headerFn: func(a *app, w int) []Line {
			if !a.projectsLoaded && a.projectsLoading {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading projects…", SMuted)}}
			}
			return nil
		},
	}
	for _, pr := range sessionutil.OpenProjects(a.projects) {
		pr := pr
		mark := ""
		if pr.ProjectID == sessionutil.ProjectOf(s) {
			mark = "current"
		}
		sub.items = append(sub.items, listItem{label: pr.Name, value: mark, run: func(a *app) tea.Cmd {
			a.ov = nil
			return call(func(ctx context.Context) (*wire.Session, error) {
				return a.api.MoveSession(ctx, s.SessionID, pr.ProjectID)
			}, func(u *wire.Session, err error) tea.Msg {
				return doneMsg{say: "Moved to " + pr.Name, err: err, session: u, relist: true}
			})
		}})
	}
	return sub
}

func (a *app) buildReposOverlay(s wire.Session) *listOverlay {
	sub := &listOverlay{
		kind:  ovRepos,
		title: "Git repositories · " + sessionTitle(s),
		hint:  "Enter add/remove · Esc back",
		headerFn: func(a *app, w int) []Line {
			if a.reposLoading || a.sessionReposLoading[s.SessionID] {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading GitHub repositories…", SMuted)}}
			}
			if a.reposErr != "" {
				return []Line{{S("  ✕ Could not load repositories: "+a.reposErr, SDanger)}}
			}
			if a.reposLoaded && len(a.sessionRepos[s.SessionID]) == 0 && len(a.repos) == 0 {
				return []Line{{S("  No GitHub repositories connected. Connect via barad git login.", SFaint)}}
			}
			return nil
		},
	}
	have := map[string]wire.SessionGitRepository{}
	for _, r := range a.sessionRepos[s.SessionID] {
		have[strings.ToLower(r.CanonicalPath)] = r
		repo := r
		sub.items = append(sub.items, listItem{label: "✓ " + r.CanonicalPath, value: "Enter to remove", run: func(a *app) tea.Cmd {
			sub.loading = "Removing " + repo.CanonicalPath + "…"
			return call(func(ctx context.Context) (struct{}, error) {
				return struct{}{}, a.api.RemoveRepository(ctx, s.SessionID, repo)
			}, func(_ struct{}, err error) tea.Msg {
				return doneMsg{say: "Removed " + repo.CanonicalPath, err: err, reloadReposFor: s.SessionID}
			})
		}})
	}
	for _, r := range a.repos {
		if _, ok := have[strings.ToLower(r.FullName)]; ok {
			continue
		}
		repo := r
		sub.items = append(sub.items, listItem{label: "+ " + r.FullName, value: "Enter to grant", run: func(a *app) tea.Cmd {
			sub.loading = "Granting " + repo.FullName + "…"
			return call(func(ctx context.Context) (struct{}, error) {
				return struct{}{}, a.api.AddRepository(ctx, s.SessionID, repo.SourceID, repo.FullName)
			}, func(_ struct{}, err error) tea.Msg {
				return doneMsg{say: "Granted " + repo.FullName, err: err, reloadReposFor: s.SessionID}
			})
		}})
	}
	return sub
}

func (a *app) buildEnvOverlay(owner api.EnvironmentOwner, title string) *listOverlay {
	key := owner.Kind + "/" + owner.ID
	sub := &listOverlay{
		kind:  ovEnv,
		title: title,
		hint:  "Enter to edit/remove · Esc back",
		headerFn: func(a *app, w int) []Line {
			if a.envLoading[key] {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading variables…", SMuted)}}
			}
			return nil
		},
	}
	ev := a.envs[key]
	sub.items = append(sub.items,
		listItem{label: "+ Add variable (KEY=VALUE)", run: func(a *app) tea.Cmd {
			sub.input = &inputPrompt{
				label: "Enter NAME=VALUE:",
				submit: func(a *app, val string) tea.Cmd {
					name, v, ok := strings.Cut(val, "=")
					if !ok || strings.TrimSpace(name) == "" {
						a.flash("Use NAME=VALUE format", true)
						return nil
					}
					a.setOverlayLoading("Saving variables…")
					return a.mutateEnv(owner, []wire.EnvironmentVariable{{Name: strings.TrimSpace(name), Value: v}}, nil)
				},
			}
			return nil
		}},
		listItem{label: "+ Add secret variable (KEY=VALUE)", run: func(a *app) tea.Cmd {
			sub.input = &inputPrompt{
				label: "Enter NAME=VALUE (stored as secret):", secret: true,
				submit: func(a *app, val string) tea.Cmd {
					name, v, ok := strings.Cut(val, "=")
					if !ok || strings.TrimSpace(name) == "" {
						a.flash("Use NAME=VALUE format", true)
						return nil
					}
					a.setOverlayLoading("Saving variables…")
					return a.mutateEnv(owner, []wire.EnvironmentVariable{{Name: strings.TrimSpace(name), Value: v, Secret: true}}, nil)
				},
			}
			return nil
		}},
	)
	if ev != nil {
		for _, v := range ev.Variables {
			vr := v
			val := vr.Value
			if vr.Secret {
				val = "(secret)"
			}
			sub.items = append(sub.items, listItem{label: vr.Name, value: val + " · Enter removes", danger: true, run: func(a *app) tea.Cmd {
				sub.confirm = &confirmPrompt{
					question: "Remove variable " + vr.Name + "?",
					run: func(a *app) tea.Cmd {
						a.setOverlayLoading("Removing " + vr.Name + "…")
						return a.mutateEnv(owner, nil, []string{vr.Name})
					},
				}
				return nil
			}})
		}
	}
	return sub
}

func (a *app) mutateEnv(owner api.EnvironmentOwner, set []wire.EnvironmentVariable, remove []string) tea.Cmd {
	return call(func(ctx context.Context) (*wire.EnvironmentView, error) {
		cur, err := a.api.Environment(ctx, owner)
		if err != nil {
			return nil, err
		}
		return a.api.ChangeEnvironment(ctx, owner, wire.EnvironmentMutation{
			ExpectedRevision: cur.Revision, SetVariables: set, RemoveVariables: remove,
		})
	}, func(view *wire.EnvironmentView, err error) tea.Msg {
		return envLoadedMsg{key: owner.Kind + "/" + owner.ID, view: view, err: err, saved: true}
	})
}

func (a *app) loadPublications(sessionID string) tea.Cmd {
	return call(func(ctx context.Context) ([]api.Publication, error) {
		return a.api.Publications(ctx, sessionID)
	}, func(pubs []api.Publication, err error) tea.Msg {
		return effectMsg(func(a *app) tea.Cmd {
			if err != nil {
				a.flash(err.Error(), true)
				a.setOverlayLoading("")
				return nil
			}
			a.refreshListOverlay(ovPublications, func(*listOverlay) *listOverlay { return a.buildPublicationsOverlay(sessionID, pubs) })
			return nil
		})
	})
}

func (a *app) buildPublicationsOverlay(sessionID string, pubs []api.Publication) *listOverlay {
	ov := &listOverlay{
		kind:  ovPublications,
		title: "Published links",
		hint:  "Enter open/publish · d unpublish · Esc back",
	}
	ov.items = append(ov.items, listItem{label: "+ Publish transcript link", value: "read-only snapshot", run: func(a *app) tea.Cmd {
		ov.loading = "Publishing share link…"
		return call(func(ctx context.Context) (*api.Share, error) {
			return a.api.Share(ctx, sessionID)
		}, func(sh *api.Share, err error) tea.Msg {
			if err != nil {
				return doneMsg{err: err}
			}
			return effectMsg(func(a *app) tea.Cmd {
				a.ov = nil
				a.flash("Share link printed above", false)
				line := Line{S("Published share link: ", SMuted), S(sh.URL, linked(SAgent.Underline(true), sh.URL))}.Paint(nil, 0)
				return a.sb.queuePrint([]string{"", line})
			})
		})
	}})
	for _, p := range pubs {
		pub := p
		lbl := pub.Source
		if lbl == "" {
			lbl = pub.ID
		}
		ov.items = append(ov.items, listItem{label: lbl + "  (" + pub.ID + ")", value: pub.URL, run: func(a *app) tea.Cmd {
			if err := OpenURL(pub.URL); err != nil {
				a.flash(pub.URL, false)
			} else {
				a.flash("Opened "+pub.URL, false)
			}
			return nil
		}})
	}
	ov.onKey = func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
		if k.String() == "d" && ov.sel >= 1 && ov.sel-1 < len(pubs) {
			pub := pubs[ov.sel-1]
			ov.confirm = &confirmPrompt{
				question: "Unpublish " + pub.ID + " (" + pub.URL + ")? Its link will stop working.",
				run: func(a *app) tea.Cmd {
					a.setOverlayLoading("Unpublishing " + pub.ID + "…")
					return call(func(ctx context.Context) ([]api.Publication, error) {
						if err := a.api.DeletePublication(ctx, sessionID, pub.ID); err != nil {
							return nil, err
						}
						return a.api.Publications(ctx, sessionID)
					}, func(next []api.Publication, err error) tea.Msg {
						return effectMsg(func(a *app) tea.Cmd {
							if err != nil {
								a.flash(err.Error(), true)
								a.setOverlayLoading("")
								return nil
							}
							a.refreshListOverlay(ovPublications, func(*listOverlay) *listOverlay { return a.buildPublicationsOverlay(sessionID, next) })
							return nil
						})
					})
				},
			}
			return nil, true
		}
		return nil, false
	}
	return ov
}

// ---------------------------------------------------------------- /files

func (a *app) openFilesOverlay(dir string) tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	if a.conv.session.MachineStatus != wire.MachineStatusHydrated {
		a.flash("Workspace is asleep — wake it first (/settings → Wake)", true)
		return nil
	}
	absDir := sessionutil.WorkspaceAbsPath(dir)
	ov := &listOverlay{kind: ovFiles, title: "Files · " + absDir, loading: "Loading " + absDir + "…", loadingDir: absDir, hint: "Esc cancel"}
	a.ov = ov
	return a.fetchFiles(a.conv.id, absDir, true)
}

func (a *app) fetchFiles(sessionID, dir string, forOverlay bool) tea.Cmd {
	return call(func(ctx context.Context) ([]wire.FileEntry, error) {
		absDir := sessionutil.WorkspaceAbsPath(dir)
		var all []wire.FileEntry
		cursor := ""
		for {
			page, err := a.api.ListFiles(ctx, sessionID, absDir, cursor)
			if err != nil {
				return nil, err
			}
			all = append(all, page.Entries...)
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		return all, nil
	}, func(entries []wire.FileEntry, err error) tea.Msg {
		return filesLoadedMsg{sessionID: sessionID, dir: dir, entries: entries, err: err, openOverlay: forOverlay}
	})
}

func (a *app) buildFilesOverlay(sessionID, dir string, entries []wire.FileEntry) *listOverlay {
	absDir := sessionutil.WorkspaceAbsPath(dir)
	ov := &listOverlay{
		kind:  ovFiles,
		title: "Files · " + absDir,
		hint:  "Enter open/preview · i insert @path · Esc close",
	}
	if absDir != "/" {
		parent := path.Dir(absDir)
		ov.items = append(ov.items, listItem{label: "../", value: parent, run: func(a *app) tea.Cmd {
			ov.loading = "Loading " + parent + "…"
			ov.loadingDir = parent
			return a.fetchFiles(sessionID, parent, true)
		}})
	}
	sort.Slice(entries, func(i, j int) bool {
		if (entries[i].Type == "directory") != (entries[j].Type == "directory") {
			return entries[i].Type == "directory"
		}
		return entries[i].Name < entries[j].Name
	})
	for _, e := range entries {
		entry := e
		full := path.Join(absDir, entry.Name)
		if entry.Type == "directory" {
			ov.items = append(ov.items, listItem{label: entry.Name + "/", value: "dir", run: func(a *app) tea.Cmd {
				ov.loading = "Loading " + full + "…"
				ov.loadingDir = full
				return a.fetchFiles(sessionID, full, true)
			}})
		} else {
			ov.items = append(ov.items, listItem{label: entry.Name, value: fmt.Sprintf("%d B", entry.Size), run: func(a *app) tea.Cmd {
				ov.loading = "Reading " + full + "…"
				return call(func(ctx context.Context) (string, error) {
					rc, err := a.api.ReadFile(ctx, sessionID, full, 32768)
					if err != nil {
						return "", err
					}
					defer rc.Close()
					data, err := io.ReadAll(rc)
					if err != nil {
						return "", err
					}
					if len(data) == 0 {
						return "(empty)", nil
					}
					return string(data), nil
				}, func(content string, err error) tea.Msg {
					return effectMsg(func(a *app) tea.Cmd {
						lo, ok := a.ov.(*listOverlay)
						if !ok || lo.kind != ovFiles || a.conv == nil || a.conv.id != sessionID {
							return nil
						}
						lo.loading = ""
						if err != nil {
							a.flash(err.Error(), true)
							return nil
						}
						lo.viewer = &textViewer{
							title: "File · " + full,
							lines: codeLines(content, filepath.Ext(full), max(30, a.w-4)),
						}
						return nil
					})
				})
			}})
		}
	}
	ov.onKey = func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
		if k.String() == "i" && ov.sel >= 0 && ov.sel < len(ov.items) {
			name := strings.TrimSuffix(ov.items[ov.sel].label, "/")
			if name != ".." {
				full := path.Join(absDir, name)
				insert := full
				if strings.HasPrefix(full, "/workspace/") {
					insert = strings.TrimPrefix(full, "/workspace/")
				}
				a.comp.Insert("@" + insert + " ")
				a.ov = nil
				a.flash("Inserted @"+insert, false)
				return nil, true
			}
		}
		return nil, false
	}
	return ov
}

// ---------------------------------------------------------------- /tools

func (a *app) openToolsOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	steps := a.conv.allSteps()
	ov := &listOverlay{
		kind:  ovTools,
		title: fmt.Sprintf("Tools & History (%d steps)", len(steps)),
		hint:  "Enter inspect diff/output · o load older history · Esc close",
	}
	if a.conv.hasOlder {
		ov.items = append(ov.items, listItem{label: "↑ Load older transcript history", value: "earlier turns", run: func(a *app) tea.Cmd {
			a.ov = nil
			return a.loadOlder()
		}})
	}
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		lbl := s.kind
		if t := strings.TrimSpace(toolSummary(s)); t != "" {
			if nl := strings.IndexByte(t, '\n'); nl >= 0 {
				t = t[:nl]
			}
			lbl += "  " + ansi.Truncate(t, 44, "…")
		} else if s.kind == "reasoning" {
			first, _, _ := strings.Cut(strings.TrimSpace(s.think), "\n")
			lbl = "reasoning  " + ansi.Truncate(first, 42, "…")
		}
		val := "✓"
		if s.result != nil {
			if f := s.resultData().failure(s.kind); f != "" {
				val = "✕ failed"
			}
		} else if s.kind != "reasoning" {
			val = "running"
		}
		stRef := s
		ov.items = append(ov.items, listItem{label: lbl, value: val, run: func(a *app) tea.Cmd {
			ov.viewer = &textViewer{
				title: "Inspect · " + stRef.kind,
				lines: renderStep(stRef, false, max(40, a.w-2), prefs.WorkFull, a.frame),
			}
			return nil
		}})
	}
	ov.onKey = func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
		if k.String() == "o" && a.conv.hasOlder {
			a.ov = nil
			return a.loadOlder(), true
		}
		return nil, false
	}
	a.ov = ov
	return nil
}

// ---------------------------------------------------------------- /projects

func (a *app) openProjectsOverlay() tea.Cmd {
	a.ov = a.buildProjectsOverlay()
	return a.loadProjects()
}

func (a *app) buildProjectsOverlay() *listOverlay {
	ov := &listOverlay{
		kind:  ovProjects,
		title: "Projects",
		hint:  "Enter manage · Esc close",
		headerFn: func(a *app, w int) []Line {
			if !a.projectsLoaded && a.projectsLoading {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading projects…", SMuted)}}
			}
			return nil
		},
	}
	ov.items = append(ov.items, listItem{label: "+ New project", run: func(a *app) tea.Cmd {
		ov.input = &inputPrompt{
			label: "New project name:",
			submit: func(a *app, name string) tea.Cmd {
				if name == "" {
					return nil
				}
				return call(func(ctx context.Context) (*wire.Project, error) {
					return a.api.CreateProject(ctx, api.ProjectSettings{Name: name, Repositories: []wire.ProjectRepository{}})
				}, func(p *wire.Project, err error) tea.Msg {
					return doneMsg{say: "Created project " + name, err: err, reloadProjects: true}
				})
			},
		}
		return nil
	}})
	for _, pr := range sessionutil.OpenProjects(a.projects) {
		pr := pr
		desc := "no default harness"
		if pr.Agent != nil {
			desc = strings.TrimSpace(pr.Agent.Agent + " " + pr.Agent.Model)
		}
		ov.items = append(ov.items, listItem{label: pr.Name, value: desc, run: func(a *app) tea.Cmd {
			sub := ov.push(&listOverlay{kind: ovProjectDetail, title: "Project · " + pr.Name, hint: "Enter select · Esc back"})
			sub.items = append(sub.items, listItem{label: "Environment & secrets", run: func(a *app) tea.Cmd {
				owner := api.EnvironmentOwner{Kind: "projects", ID: pr.ProjectID}
				a.ov = sub.push(a.buildEnvOverlay(owner, "Project env · "+pr.Name))
				return a.loadEnv(owner)
			}})
			if pr.ProjectID != wire.DefaultProjectID {
				sub.items = append(sub.items,
					listItem{label: "Rename project", value: pr.Name, run: func(a *app) tea.Cmd {
						ed := Editor{}
						ed.Insert(pr.Name)
						sub.input = &inputPrompt{
							label: "Rename project:", editor: ed,
							submit: func(a *app, name string) tea.Cmd {
								if name == "" {
									return nil
								}
								in := api.SettingsOfProject(pr)
								in.Name = name
								return call(func(ctx context.Context) (*wire.Project, error) {
									return a.api.UpdateProject(ctx, pr.ProjectID, in)
								}, func(_ *wire.Project, err error) tea.Msg {
									return doneMsg{say: "Renamed project", err: err, reloadProjects: true}
								})
							},
						}
						return nil
					}},
					listItem{label: "Delete project", value: "sessions move to Default", danger: true, run: func(a *app) tea.Cmd {
						sub.confirm = &confirmPrompt{
							question: "Delete project " + pr.Name + "? Sessions move to Default.",
							run: func(a *app) tea.Cmd {
								a.ov = ov
								return call(func(ctx context.Context) (struct{}, error) {
									return struct{}{}, a.api.DeleteProject(ctx, pr.ProjectID)
								}, func(_ struct{}, err error) tea.Msg {
									return doneMsg{say: "Deleted project " + pr.Name, err: err, reloadProjects: true}
								})
							},
						}
						return nil
					}},
				)
			}
			a.ov = sub
			return nil
		}})
	}
	return ov
}

// ---------------------------------------------------------------- /usage

type usagePanelState struct {
	days      int
	tab       int
	report    *wire.UsageReport
	workspace *wire.WorkspaceUsage
	balance   *wire.BillingAccount
}

func (a *app) openUsageOverlay() tea.Cmd {
	st := &usagePanelState{days: 30}
	var ov *listOverlay
	load := func() tea.Cmd {
		days := st.days
		tz := sessionutil.TimeZone()
		ov.loading = "Loading usage…"
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			rep, err := a.api.Usage(ctx, days, tz)
			if err != nil {
				return effectMsg(func(a *app) tea.Cmd { ov.loading = ""; a.flash(err.Error(), true); return nil })
			}
			ws, err := a.api.WorkspaceUsage(ctx, days, tz)
			if err != nil {
				return effectMsg(func(a *app) tea.Cmd { ov.loading = ""; a.flash(err.Error(), true); return nil })
			}
			bal, _ := a.api.Billing(ctx)
			return effectMsg(func(a *app) tea.Cmd {
				if st.days != days {
					return nil
				}
				st.report, st.workspace, st.balance = rep, ws, bal
				ov.loading = ""
				return nil
			})
		}
	}
	ov = &listOverlay{
		kind:    ovUsage,
		title:   fmt.Sprintf("Usage · last %d days", st.days),
		hint:    "←/→ range (7/30/90d) · Tab switch view · Esc close",
		loading: "Loading usage…",
		headerFn: func(a *app, w int) []Line {
			if st.report == nil || st.workspace == nil {
				return nil
			}
			bal := "—"
			if st.balance != nil {
				bal = sessionutil.Money(st.balance.BalanceUSDNanos)
			}
			t, m := st.workspace.Totals, st.report.Totals
			lines := []Line{
				{S("  Compute:   ", SMuted), S(sessionutil.Money(t.ChargedUSDNanos), SText.Bold(true)), S(fmt.Sprintf("  (%dh %02dm · %d runs · %s balance)", t.BilledMinutes/60, t.BilledMinutes%60, t.Runs, bal), SFaint)},
				{S("  Inference: ", SMuted), S(sessionutil.Tokens(m.ProcessedTokens)+" tokens", SText.Bold(true)), S(fmt.Sprintf("  (%s API equiv)", sessionutil.Money(m.APIEquivalentCost.Nanodollars())), SFaint)},
			}
			if st.tab == 0 {
				lines = append(lines, Line{S("  By model (Tab for sessions):", SFaint)})
				for i, b := range st.report.Models {
					if i >= 6 {
						break
					}
					lines = append(lines, spread(
						Line{S("    "+b.Model, SSec)},
						Line{S(sessionutil.Tokens(b.Metrics.ProcessedTokens)+" tok · "+sessionutil.Money(b.Metrics.APIEquivalentCost.Nanodollars()), SFaint)}, w))
				}
			} else {
				lines = append(lines, Line{S("  By session (Tab for models):", SFaint)})
				for i, ws := range st.workspace.Workspaces {
					if i >= 6 {
						break
					}
					name := ws.SessionID
					for _, s := range a.sessions {
						if s.SessionID == ws.SessionID {
							name = sessionTitle(s)
							break
						}
					}
					lines = append(lines, spread(
						Line{S("    "+ansi.Truncate(name, max(12, w/2), "…"), SSec)},
						Line{S(fmt.Sprintf("%dm · %s", ws.BilledMinutes, sessionutil.Money(ws.ChargedUSDNanos)), SFaint)}, w))
				}
			}
			return lines
		},
		onKey: func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
			switch k.String() {
			case "tab":
				st.tab = 1 - st.tab
				return nil, true
			case "left", "right":
				ranges := []int{7, 30, 90}
				i := slices.Index(ranges, st.days)
				if i < 0 {
					i = 1
				}
				if k.String() == "left" {
					i = max(0, i-1)
				} else {
					i = min(len(ranges)-1, i+1)
				}
				if ranges[i] != st.days {
					st.days = ranges[i]
					st.report, st.workspace = nil, nil
					ov.title = fmt.Sprintf("Usage · last %d days", st.days)
					return load(), true
				}
				return nil, true
			}
			return nil, false
		},
	}
	a.ov = ov
	return load()
}

// ---------------------------------------------------------------- /billing

type billingPanelState struct {
	balance *wire.BillingAccount
	history []wire.BillingEntry
}

func (a *app) openBillingOverlay() tea.Cmd {
	st := &billingPanelState{}
	var reload func() tea.Cmd
	build := func() *listOverlay {
		ov := &listOverlay{
			kind:  ovBilling,
			title: "Billing & Credits",
			hint:  "Enter select · Esc close",
			headerFn: func(a *app, w int) []Line {
				if st.balance == nil {
					return nil
				}
				terms := "accepted (" + st.balance.TermsVersion + ")"
				if !st.balance.TermsAccepted {
					terms = "not accepted"
				}
				return []Line{
					{S("  Balance: ", SMuted), S(sessionutil.Money(st.balance.BalanceUSDNanos), SOk.Bold(true)), S("  ·  rate "+sessionutil.Money(st.balance.WorkspaceRateUSDNanosPerHour)+"/hr awake", SFaint)},
					{S("  Terms:   ", SMuted), S(terms, SSec)},
				}
			},
		}
		if st.balance == nil {
			ov.loading = "Loading billing…"
		}
		ov.items = append(ov.items,
			listItem{label: "Buy credits (opens checkout in browser)", run: func(a *app) tea.Cmd {
				ov.input = &inputPrompt{
					label: "Amount in USD (e.g. 25):",
					submit: func(a *app, val string) tea.Cmd {
						dollars, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(val), "$"), 64)
						if err != nil || math.IsNaN(dollars) || math.IsInf(dollars, 0) || dollars <= 0 {
							a.flash("Enter a positive dollar amount", true)
							return nil
						}
						cents := int64(math.Round(dollars * 100))
						if cents <= 0 {
							a.flash("Enter a positive dollar amount", true)
							return nil
						}
						ver := ""
						if st.balance != nil {
							ver = st.balance.TermsVersion
						}
						return call(func(ctx context.Context) (*wire.Checkout, error) {
							return a.api.Checkout(ctx, sessionutil.RandomID("cli_", 8), cents, ver)
						}, func(ch *wire.Checkout, err error) tea.Msg {
							if err != nil {
								return doneMsg{err: err}
							}
							_ = OpenURL(ch.URL)
							return doneMsg{say: "Checkout opened: " + ch.URL}
						})
					},
				}
				return nil
			}},
			listItem{label: "View billing history", valueFn: func(a *app) string {
				if st.balance == nil {
					return Spinner[a.frame%len(Spinner)] + " loading…"
				}
				return fmt.Sprintf("%d entries", len(st.history))
			}, run: func(a *app) tea.Cmd {
				var lines []Line
				for _, e := range st.history {
					lines = append(lines, Line{
						S(PadRight(e.EffectiveAt.Local().Format("2 Jan 15:04"), 14), SFaint),
						S(PadRight(e.Kind, 20), SSec),
						S(sessionutil.Money(e.AmountUSDNanos), SText),
					})
				}
				if len(lines) == 0 {
					lines = []Line{{S("No billing entries yet.", SFaint)}}
				}
				ov.viewer = &textViewer{title: "Billing history", lines: lines}
				return nil
			}},
		)
		if st.balance != nil && !st.balance.TermsAccepted {
			ver := st.balance.TermsVersion
			ov.items = append(ov.items, listItem{label: "Accept Terms of Service (" + ver + ")", run: func(a *app) tea.Cmd {
				return call(func(ctx context.Context) (struct{}, error) {
					return struct{}{}, a.api.AcceptTerms(ctx, ver)
				}, func(_ struct{}, err error) tea.Msg {
					return effectMsg(func(a *app) tea.Cmd {
						if err != nil {
							a.flash(err.Error(), true)
							return nil
						}
						a.flash("Terms accepted", false)
						return reload()
					})
				})
			}})
		}
		return ov
	}
	reload = func() tea.Cmd {
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			bal, err := a.api.Billing(ctx)
			if err != nil {
				return effectMsg(func(a *app) tea.Cmd { a.setOverlayLoading(""); a.flash(err.Error(), true); return nil })
			}
			hist, _ := a.api.BillingHistory(ctx, "")
			var entries []wire.BillingEntry
			if hist != nil {
				entries = hist.Entries
			}
			return effectMsg(func(a *app) tea.Cmd {
				st.balance, st.history = bal, entries
				a.refreshListOverlay(ovBilling, func(*listOverlay) *listOverlay { return build() })
				return nil
			})
		}
	}
	a.ov = build()
	return reload()
}

// ---------------------------------------------------------------- /account

type accountPanelState struct {
	github   *wire.GitHubAccount
	identity *wire.GitSettings
	loaded   bool
}

func (a *app) openAccountOverlay() tea.Cmd {
	st := &accountPanelState{}
	var build func() *listOverlay
	build = func() *listOverlay {
		enterMode := "Enter sends (Shift/Alt+Enter newline)"
		if a.prefs.Newline {
			enterMode = "Enter newline (Alt+Enter sends)"
		}
		ov := &listOverlay{
			kind:  ovAccount,
			title: "Account & Preferences",
			hint:  "Enter toggle/open · Esc close",
			headerFn: func(a *app, w int) []Line {
				email := a.api.Email()
				if email == "" {
					email = "(signed in)"
				}
				line := Line{S("  Signed in as ", SMuted), S(email, SText.Bold(true)), S("  ·  barad "+a.opts.Version, SFaint)}
				if a.updateVersion != "" {
					line = append(line, S("  ("+a.updateVersion+" available — run `barad update`)", SWarn))
				}
				return []Line{line}
			},
			items: []listItem{
				{label: "Theme", value: a.prefs.Theme + " (" + activeTheme + ")", run: func(a *app) tea.Cmd {
					prevTheme := activeTheme
					i := slices.Index(Themes, a.prefs.Theme)
					next := Themes[(i+1)%len(Themes)]
					a.updatePrefs(func(p *prefs.Prefs) { p.Theme = next })
					applyTheme(resolveTheme(a.prefs.Theme, a.terminalLight))
					a.refreshListOverlay(ovAccount, func(*listOverlay) *listOverlay { return build() })
					if activeTheme != prevTheme && a.conv != nil && a.conv.initialized {
						return a.sb.scheduleReset(a.conv.id, a.inAltScreen())
					}
					return nil
				}},
				{label: "Composer Enter key", value: enterMode, run: func(a *app) tea.Cmd {
					a.updatePrefs(func(p *prefs.Prefs) { p.Newline = !p.Newline })
					a.refreshListOverlay(ovAccount, func(*listOverlay) *listOverlay { return build() })
					return nil
				}},
				{label: "Tool output verbosity (Ctrl+T)", value: a.prefs.Work.String(), run: func(a *app) tea.Cmd {
					cmd := a.cycleWork()
					a.refreshListOverlay(ovAccount, func(*listOverlay) *listOverlay { return build() })
					return cmd
				}},
				{label: "GitHub", valueFn: func(a *app) string {
					if !st.loaded {
						return Spinner[a.frame%len(Spinner)] + " loading…"
					}
					if st.github != nil && st.github.SignedIn {
						return "signed in as " + st.github.Login
					}
					return "signed out"
				}, run: func(a *app) tea.Cmd {
					return call(func(ctx context.Context) (*wire.GitHubLink, error) {
						return a.api.GitHubSignIn(ctx)
					}, func(l *wire.GitHubLink, err error) tea.Msg {
						if err != nil {
							return doneMsg{err: err}
						}
						_ = OpenURL(l.URL)
						return doneMsg{say: "Opened GitHub sign-in: " + l.URL}
					})
				}},
				{label: "Git commit identity", valueFn: func(a *app) string {
					if !st.loaded {
						return Spinner[a.frame%len(Spinner)] + " loading…"
					}
					if st.identity == nil {
						return "—"
					}
					author, _ := api.Identity(*st.identity)
					return author
				}, run: func(a *app) tea.Cmd {
					a.flash("Edit with: barad git identity --name … --email …", false)
					return nil
				}},
			},
		}
		if !st.loaded {
			ov.loading = "Loading account info…"
		}
		return ov
	}
	a.ov = build()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		gh, err := a.api.GitHub(ctx)
		var id *wire.GitSettings
		if err == nil {
			id, _ = a.api.GitSettings(ctx)
		}
		return effectMsg(func(a *app) tea.Cmd {
			st.loaded = true
			if err == nil {
				st.github, st.identity = gh, id
			}
			a.refreshListOverlay(ovAccount, func(*listOverlay) *listOverlay { return build() })
			return nil
		})
	}
}
