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

type overlayTopic uint32

const (
	topicSession overlayTopic = 1 << iota
	topicAgents
	topicProjects
	topicRepos
	topicSessionRepos
	topicEnv
	topicTunnels
)

// busyToken scopes an in-flight overlay mutation to a specific overlay instance
// and generation so late completions can never unlock an unrelated overlay.
type busyToken struct {
	ovID uint64
	gen  uint64
}

// listOverlay is the stable modal controller for /new, /model, /settings,
// /files, /tools, /projects, /usage, /billing, /account, /tunnels, and /queue.
// Durable controller state (id, parent, sel, input, confirm, viewer, busy,
// errMsg) lives on the single instance allocated on open/push, while refresh(a, o)
// repopulates view rows in place from live app state.
type listOverlay struct {
	id                    uint64
	kind                  overlayKind
	title                 string
	hint                  string
	busy                  string // blocking in-flight mutation; persists across data refreshes
	busyGen               uint64
	loading               string // passive initial/background data load; non-blocking when items exist
	reqGen                uint64
	allowKeysWhileLoading bool
	errMsg                string
	topics                overlayTopic
	animating             func(a *app) bool
	refresh               func(a *app, o *listOverlay)
	onCreateErr           func(a *app, err error)
	items                 []listItem
	sel                   int
	parent                *listOverlay
	input                 *inputPrompt
	confirm               *confirmPrompt
	viewer                *textViewer
	onKey                 func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool)
	headerFn              func(a *app, w int) []Line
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

func (o *listOverlay) sync(a *app) {
	if o == nil {
		return
	}
	if o.refresh != nil {
		o.refresh(a, o)
	}
	if len(o.items) > 0 {
		o.sel = min(o.sel, len(o.items)-1)
		if o.sel < 0 {
			o.sel = 0
		}
	} else {
		o.sel = 0
	}
}

func (o *listOverlay) beginBusy(label string) busyToken {
	o.busyGen++
	o.busy = label
	return busyToken{ovID: o.id, gen: o.busyGen}
}

func (o *listOverlay) isAnimating(a *app) bool {
	return o.busy != "" || o.loading != "" || (o.animating != nil && o.animating(a))
}

func (a *app) openOverlay(o *listOverlay) *listOverlay {
	a.nextOvID++
	o.id = a.nextOvID
	o.sync(a)
	a.ov = o
	return o
}

func (a *app) pushOverlay(child *listOverlay) *listOverlay {
	if cur, ok := a.ov.(*listOverlay); ok {
		child.parent = cur
	}
	return a.openOverlay(child)
}

func (a *app) notifyOverlay(topic overlayTopic) {
	if lo, ok := a.ov.(*listOverlay); ok && lo.topics&topic != 0 {
		lo.sync(a)
	}
}

func (a *app) endBusy(tok busyToken) {
	if tok.ovID == 0 {
		return
	}
	if lo, ok := a.ov.(*listOverlay); ok && lo.id == tok.ovID && lo.busyGen == tok.gen {
		lo.busy = ""
	}
}

func (a *app) closeOverlayID(ovID uint64) {
	if ovID == 0 {
		return
	}
	if lo, ok := a.ov.(*listOverlay); ok && lo.id == ovID {
		a.ov = nil
	}
}

func (o *listOverlay) dismiss(a *app) {
	if o.parent != nil {
		parent := o.parent
		parent.sync(a)
		a.ov = parent
	} else {
		a.ov = nil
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
			if o.busy != "" {
				return nil
			}
			fn := o.confirm.run
			o.confirm = nil
			return fn(a)
		case "n", "N", "esc":
			o.confirm = nil
		}
		return nil
	}
	if o.input != nil {
		o.input.editor.SingleLine = !o.input.multiline
		switch ks {
		case "esc":
			o.input = nil
		case "enter":
			if o.busy != "" {
				return nil
			}
			val := strings.TrimSpace(o.input.editor.Value())
			fn := o.input.submit
			o.input = nil
			return fn(a, val)
		default:
			if o.busy == "" {
				o.input.editor.Key(k, max(16, a.w-6))
			}
		}
		return nil
	}
	if o.busy != "" {
		if ks == "esc" {
			o.dismiss(a)
		}
		return nil
	}
	if o.loading != "" && len(o.items) == 0 {
		if ks == "esc" {
			o.dismiss(a)
			return nil
		}
		if o.allowKeysWhileLoading && o.onKey != nil {
			if cmd, handled := o.onKey(a, k); handled {
				return cmd
			}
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
		o.dismiss(a)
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
		q := ansi.Truncate(singleLinePaste(o.confirm.question), max(12, w-3), "…")
		return []Line{
			{S("⚠ ", SWarn.Bold(true)), S(q, SText.Bold(true))},
			{S("  Press y/Enter to confirm, or n/Esc to cancel", SMuted)},
		}
	}
	if o.input != nil {
		var ed []Line
		if o.input.secret {
			stars := strings.Repeat("•", len(o.input.editor.Text))
			ed = []Line{{S(stars, SText), S(" ", SCursor)}}
		} else {
			maxLines := 1
			if o.input.multiline {
				maxLines = min(6, max(1, maxH-3))
			}
			ed = o.input.editor.Lines(max(12, w-4), maxLines, SText, "", true)
		}
		lines := make([]Line, 0, len(ed)+2)
		lines = append(lines, Line{S(singleLinePaste(o.input.label), SMuted)})
		for i, l := range ed {
			pref := "  "
			if i == 0 {
				pref = "❯ "
			}
			lines = append(lines, append(Line{S(pref, SAccent)}, l...))
		}
		hint := "  Enter save · Esc cancel"
		if o.input.multiline {
			hint = "  Enter save · Shift+Enter newline · Esc cancel"
		}
		lines = append(lines, Line{S(hint, SFaint)})
		return lines
	}

	var out []Line
	if o.headerFn != nil {
		out = append(out, o.headerFn(a, w)...)
	}
	statusMsg := o.busy
	if statusMsg == "" {
		statusMsg = o.loading
	}
	if statusMsg != "" {
		out = append(out, Line{S("  "+Spinner[a.frame%len(Spinner)]+" "+singleLinePaste(statusMsg), SMuted)})
	}
	if len(o.items) == 0 {
		if o.headerFn == nil && statusMsg == "" {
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
			label := singleLinePaste(it.label)
			val := it.value
			if it.valueFn != nil {
				val = it.valueFn(a)
			}
			if val != "" {
				val = singleLinePaste(val)
				maxLabelW := max(12, w-12)
				left := Line{S(pref, SAccent), S(ansi.Truncate(label, maxLabelW, "…"), st)}
				valW := max(8, w-left.Width()-3)
				right := Line{S(ansi.Truncate(val, valW, "…"), SFaint)}
				out = append(out, spread(left, right, w))
			} else {
				left := Line{S(pref, SAccent), S(ansi.Truncate(label, max(10, w-2), "…"), st)}
				out = append(out, left)
			}
		}
	}
	if o.hint != "" {
		out = append(out, Line{S("  "+ansi.Truncate(singleLinePaste(o.hint), max(10, w-2), "…"), SFaint)})
	}
	return out
}

// ---------------------------------------------------------------- /settings

func (a *app) openSettingsOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	sid := a.conv.id
	a.openOverlay(a.newSettingsOverlay())
	return tea.Batch(a.loadSessionRepos(sid), a.loadEnv(api.EnvironmentOwner{Kind: "sessions", ID: sid}))
}

func (a *app) newSettingsOverlay() *listOverlay {
	return &listOverlay{
		kind:   ovSettings,
		hint:   "↑/↓ move · Enter select · Esc close",
		topics: topicSession | topicProjects | topicSessionRepos | topicEnv,
		animating: func(a *app) bool {
			if a.conv == nil {
				return false
			}
			sid := a.conv.id
			return (!a.sessionReposLoaded[sid] && a.sessionReposLoading[sid]) || a.envLoading["sessions/"+sid]
		},
		refresh: func(a *app, o *listOverlay) {
			if a.conv == nil {
				o.title = "Session settings"
				o.items = nil
				return
			}
			s := a.conv.session
			sid := s.SessionID
			projName := wire.DefaultProjectName
			for _, p := range a.projects {
				if p.ProjectID == sessionutil.ProjectOf(s) {
					projName = p.Name
					break
				}
			}
			envKey := "sessions/" + sid
			o.title = "Session settings · " + sessionTitle(s)
			o.items = nil

			if !s.IsV2() {
				o.items = append(o.items, listItem{label: "Continue in new v2 session", value: "migrates disk + transcript", run: func(a *app) tea.Cmd {
					a.closeOverlayID(o.id)
					return a.continueCurrentSession()
				}})
			}

			o.items = append(o.items,
				listItem{label: "Rename session", value: sessionTitle(s), run: func(a *app) tea.Cmd {
					cur := s
					if a.conv != nil {
						cur = a.conv.session
					}
					ed := Editor{SingleLine: true}
					ed.Insert(cur.Name)
					o.input = &inputPrompt{
						label: "New session name:", editor: ed,
						submit: func(a *app, val string) tea.Cmd {
							if val == "" || a.conv == nil {
								return nil
							}
							live := a.conv.session
							st := api.SettingsOf(live)
							st.Name = val
							tok := o.beginBusy("Renaming session…")
							return call(func(ctx context.Context) (*wire.Session, error) {
								return a.api.UpdateSettings(ctx, live.SessionID, st)
							}, func(u *wire.Session, err error) tea.Msg {
								return doneMsg{say: "Renamed session", err: err, session: u, relist: true, busy: tok}
							})
						},
					}
					return nil
				}},
				listItem{label: "Move to project", value: projName, run: func(a *app) tea.Cmd {
					a.pushOverlay(a.newMoveProjectOverlay())
					if !a.projectsLoaded {
						return a.loadProjects()
					}
					return nil
				}},
				listItem{label: "Git repositories", valueFn: func(a *app) string {
					if !a.sessionReposLoaded[sid] && a.sessionReposLoading[sid] {
						return Spinner[a.frame%len(Spinner)] + " loading…"
					}
					return fmt.Sprintf("%d connected", len(a.sessionRepos[sid]))
				}, run: func(a *app) tea.Cmd {
					a.pushOverlay(a.newReposOverlay(sid))
					var cmds []tea.Cmd
					if !a.reposLoaded {
						cmds = append(cmds, a.loadRepos())
					}
					if !a.sessionReposLoaded[sid] {
						cmds = append(cmds, a.loadSessionRepos(sid))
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
					owner := api.EnvironmentOwner{Kind: "sessions", ID: sid}
					a.pushOverlay(a.newEnvOverlay(owner, "Session env · "+sessionTitle(s)))
					return a.loadEnv(owner)
				}},
				listItem{label: "Wake workspace VM", value: string(s.MachineStatus), run: func(a *app) tea.Cmd {
					a.closeOverlayID(o.id)
					return call(func(ctx context.Context) (struct{}, error) {
						return struct{}{}, a.api.Wake(ctx, sid)
					}, func(_ struct{}, err error) tea.Msg {
						return doneMsg{say: "Waking workspace…", err: err, resync: true, relist: true}
					})
				}},
				listItem{label: "Published links", value: "share & manage", run: func(a *app) tea.Cmd {
					return a.openPublicationsOverlay(sid, sessionTitle(s))
				}},
				listItem{label: "Archive session", value: "erases workspace, keeps transcript", danger: true, run: func(a *app) tea.Cmd {
					o.confirm = &confirmPrompt{
						question: "Archive " + sessionTitle(s) + "? Workspace disk is erased; transcript stays.",
						run: func(a *app) tea.Cmd {
							a.closeOverlayID(o.id)
							return call(func(ctx context.Context) (*wire.Session, error) {
								return a.api.Archive(ctx, sid)
							}, func(u *wire.Session, err error) tea.Msg {
								return doneMsg{say: "Session archived", err: err, session: u, relist: true}
							})
						},
					}
					return nil
				}},
				listItem{label: "Delete session", value: "permanent", danger: true, run: func(a *app) tea.Cmd {
					o.confirm = &confirmPrompt{
						question: "Permanently delete " + sessionTitle(s) + " and its transcript?",
						run: func(a *app) tea.Cmd {
							a.closeOverlayID(o.id)
							return call(func(ctx context.Context) (struct{}, error) {
								return struct{}{}, a.api.DeleteSession(ctx, sid)
							}, func(_ struct{}, err error) tea.Msg {
								return doneMsg{say: "Deleting session…", err: err, relist: true, detachSessionID: sid}
							})
						},
					}
					return nil
				}},
			)
		},
	}
}

func (a *app) newMoveProjectOverlay() *listOverlay {
	return &listOverlay{
		kind:   ovMoveProject,
		title:  "Move to project",
		hint:   "Enter move · Esc back",
		topics: topicProjects | topicSession,
		animating: func(a *app) bool {
			return !a.projectsLoaded && a.projectsLoading
		},
		headerFn: func(a *app, w int) []Line {
			if !a.projectsLoaded && a.projectsLoading {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading projects…", SMuted)}}
			}
			return nil
		},
		refresh: func(a *app, o *listOverlay) {
			o.items = nil
			if a.conv == nil {
				return
			}
			s := a.conv.session
			for _, pr := range sessionutil.OpenProjects(a.projects) {
				pr := pr
				mark := ""
				if pr.ProjectID == sessionutil.ProjectOf(s) {
					mark = "current"
				}
				o.items = append(o.items, listItem{label: pr.Name, value: mark, run: func(a *app) tea.Cmd {
					a.closeOverlayID(o.id)
					return call(func(ctx context.Context) (*wire.Session, error) {
						return a.api.MoveSession(ctx, s.SessionID, pr.ProjectID)
					}, func(u *wire.Session, err error) tea.Msg {
						return doneMsg{say: "Moved to " + pr.Name, err: err, session: u, relist: true}
					})
				}})
			}
		},
	}
}

func (a *app) newReposOverlay(sessionID string) *listOverlay {
	return &listOverlay{
		kind:   ovRepos,
		hint:   "Enter add/remove · Esc back",
		topics: topicRepos | topicSessionRepos | topicSession,
		animating: func(a *app) bool {
			return a.reposLoading || a.sessionReposLoading[sessionID]
		},
		headerFn: func(a *app, w int) []Line {
			if a.reposLoading || a.sessionReposLoading[sessionID] {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading GitHub repositories…", SMuted)}}
			}
			if a.reposErr != "" {
				return []Line{{S("  ✕ Could not load repositories: "+a.reposErr, SDanger)}}
			}
			if a.reposLoaded && len(a.sessionRepos[sessionID]) == 0 && len(a.repos) == 0 {
				return []Line{{S("  No GitHub repositories connected. Connect via barad git login.", SFaint)}}
			}
			return nil
		},
		refresh: func(a *app, o *listOverlay) {
			title := "Git repositories"
			if a.conv != nil && a.conv.id == sessionID {
				title += " · " + sessionTitle(a.conv.session)
			}
			o.title = title
			o.items = nil
			have := map[string]wire.SessionGitRepository{}
			for _, r := range a.sessionRepos[sessionID] {
				have[strings.ToLower(r.CanonicalPath)] = r
				repo := r
				o.items = append(o.items, listItem{label: "✓ " + r.CanonicalPath, value: "Enter to remove", run: func(a *app) tea.Cmd {
					tok := o.beginBusy("Removing " + repo.CanonicalPath + "…")
					return call(func(ctx context.Context) (struct{}, error) {
						return struct{}{}, a.api.RemoveRepository(ctx, sessionID, repo)
					}, func(_ struct{}, err error) tea.Msg {
						return doneMsg{say: "Removed " + repo.CanonicalPath, err: err, reloadReposFor: sessionID, busy: tok}
					})
				}})
			}
			for _, r := range a.repos {
				if _, ok := have[strings.ToLower(r.FullName)]; ok {
					continue
				}
				repo := r
				o.items = append(o.items, listItem{label: "+ " + r.FullName, value: "Enter to grant", run: func(a *app) tea.Cmd {
					tok := o.beginBusy("Granting " + repo.FullName + "…")
					return call(func(ctx context.Context) (struct{}, error) {
						return struct{}{}, a.api.AddRepository(ctx, sessionID, repo.SourceID, repo.FullName)
					}, func(_ struct{}, err error) tea.Msg {
						return doneMsg{say: "Granted " + repo.FullName, err: err, reloadReposFor: sessionID, busy: tok}
					})
				}})
			}
		},
	}
}

func (a *app) newEnvOverlay(owner api.EnvironmentOwner, title string) *listOverlay {
	key := owner.Kind + "/" + owner.ID
	return &listOverlay{
		kind:   ovEnv,
		title:  title,
		hint:   "Enter to edit/remove · Esc back",
		topics: topicEnv,
		animating: func(a *app) bool {
			return a.envLoading[key]
		},
		headerFn: func(a *app, w int) []Line {
			if a.envLoading[key] {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading variables…", SMuted)}}
			}
			return nil
		},
		refresh: func(a *app, o *listOverlay) {
			ev := a.envs[key]
			o.items = []listItem{
				{label: "+ Add variable (KEY=VALUE)", run: func(a *app) tea.Cmd {
					o.input = &inputPrompt{
						label:  "Enter NAME=VALUE:",
						editor: Editor{SingleLine: true},
						submit: func(a *app, val string) tea.Cmd {
							name, v, ok := strings.Cut(val, "=")
							if !ok || strings.TrimSpace(name) == "" {
								a.flash("Use NAME=VALUE format", true)
								return nil
							}
							tok := o.beginBusy("Saving variables…")
							return a.mutateEnv(owner, []wire.EnvironmentVariable{{Name: strings.TrimSpace(name), Value: v}}, nil, tok)
						},
					}
					return nil
				}},
				{label: "+ Add secret variable (KEY=VALUE)", run: func(a *app) tea.Cmd {
					o.input = &inputPrompt{
						label:  "Enter NAME=VALUE (stored as secret):",
						editor: Editor{SingleLine: true},
						secret: true,
						submit: func(a *app, val string) tea.Cmd {
							name, v, ok := strings.Cut(val, "=")
							if !ok || strings.TrimSpace(name) == "" {
								a.flash("Use NAME=VALUE format", true)
								return nil
							}
							tok := o.beginBusy("Saving variables…")
							return a.mutateEnv(owner, []wire.EnvironmentVariable{{Name: strings.TrimSpace(name), Value: v, Secret: true}}, nil, tok)
						},
					}
					return nil
				}},
			}
			if ev != nil {
				for _, v := range ev.Variables {
					vr := v
					val := vr.Value
					if vr.Secret {
						val = "(secret)"
					}
					o.items = append(o.items, listItem{label: vr.Name, value: val + " · Enter removes", danger: true, run: func(a *app) tea.Cmd {
						o.confirm = &confirmPrompt{
							question: "Remove variable " + vr.Name + "?",
							run: func(a *app) tea.Cmd {
								tok := o.beginBusy("Removing " + vr.Name + "…")
								return a.mutateEnv(owner, nil, []string{vr.Name}, tok)
							},
						}
						return nil
					}})
				}
			}
		},
	}
}

func (a *app) mutateEnv(owner api.EnvironmentOwner, set []wire.EnvironmentVariable, remove []string, tok busyToken) tea.Cmd {
	return call(func(ctx context.Context) (*wire.EnvironmentView, error) {
		cur, err := a.api.Environment(ctx, owner)
		if err != nil {
			return nil, err
		}
		return a.api.ChangeEnvironment(ctx, owner, wire.EnvironmentMutation{
			ExpectedRevision: cur.Revision, SetVariables: set, RemoveVariables: remove,
		})
	}, func(view *wire.EnvironmentView, err error) tea.Msg {
		return envLoadedMsg{key: owner.Kind + "/" + owner.ID, view: view, err: err, saved: true, busy: tok}
	})
}

func (a *app) openPublicationsOverlay(sessionID, titleSuffix string) tea.Cmd {
	var pubs []api.Publication
	loaded := false
	ov := &listOverlay{
		kind:    ovPublications,
		title:   "Published links · " + titleSuffix,
		hint:    "Enter open/publish · d unpublish · Esc back",
		loading: "Loading published links…",
	}
	ov.refresh = func(a *app, o *listOverlay) {
		o.items = nil
		if !loaded {
			return
		}
		o.items = append(o.items, listItem{label: "+ Publish transcript link", value: "read-only snapshot", run: func(a *app) tea.Cmd {
			tok := o.beginBusy("Publishing share link…")
			return call(func(ctx context.Context) (*api.Share, error) {
				return a.api.Share(ctx, sessionID)
			}, func(sh *api.Share, err error) tea.Msg {
				if err != nil {
					return doneMsg{err: err, busy: tok}
				}
				return effectMsg(func(a *app) tea.Cmd {
					a.endBusy(tok)
					a.closeOverlayID(o.id)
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
			o.items = append(o.items, listItem{label: lbl + "  (" + pub.ID + ")", value: pub.URL, run: func(a *app) tea.Cmd {
				a.openURLFlash(pub.URL, "Opened "+pub.URL)
				return nil
			}})
		}
	}
	ov.onKey = func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
		if k.String() == "d" && ov.sel >= 1 && ov.sel-1 < len(pubs) {
			pub := pubs[ov.sel-1]
			ov.confirm = &confirmPrompt{
				question: "Unpublish " + pub.ID + " (" + pub.URL + ")? Its link will stop working.",
				run: func(a *app) tea.Cmd {
					tok := ov.beginBusy("Unpublishing " + pub.ID + "…")
					ov.reqGen++
					gen := ov.reqGen
					return call(func(ctx context.Context) ([]api.Publication, error) {
						if err := a.api.DeletePublication(ctx, sessionID, pub.ID); err != nil {
							return nil, err
						}
						return a.api.Publications(ctx, sessionID)
					}, func(next []api.Publication, err error) tea.Msg {
						return effectMsg(func(a *app) tea.Cmd {
							a.endBusy(tok)
							if err != nil {
								a.flash(err.Error(), true)
								return nil
							}
							if lo, ok := a.ov.(*listOverlay); ok && lo.id == ov.id && lo.reqGen == gen {
								pubs = next
								loaded = true
								lo.loading = ""
								lo.sync(a)
							}
							return nil
						})
					})
				},
			}
			return nil, true
		}
		return nil, false
	}
	a.pushOverlay(ov)
	ov.reqGen++
	gen := ov.reqGen
	return call(func(ctx context.Context) ([]api.Publication, error) {
		return a.api.Publications(ctx, sessionID)
	}, func(list []api.Publication, err error) tea.Msg {
		return effectMsg(func(a *app) tea.Cmd {
			lo, ok := a.ov.(*listOverlay)
			if !ok || lo.id != ov.id || lo.reqGen != gen {
				return nil
			}
			lo.loading = ""
			if err != nil {
				a.flash(err.Error(), true)
				return nil
			}
			pubs = list
			loaded = true
			lo.sync(a)
			return nil
		})
	})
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
	ov := &listOverlay{
		kind:    ovFiles,
		title:   "Files · " + absDir,
		loading: "Loading " + absDir + "…",
		hint:    "Esc cancel",
	}
	a.openOverlay(ov)
	ov.reqGen++
	return a.fetchFilesForOverlay(a.conv.id, absDir, ov.id, ov.reqGen)
}

func (a *app) fetchFiles(sessionID, dir string, forOverlay bool) tea.Cmd {
	return a.fetchFilesForOverlay(sessionID, dir, 0, 0)
}

func (a *app) fetchFilesForOverlay(sessionID, dir string, ovID, reqGen uint64) tea.Cmd {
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
		return filesLoadedMsg{sessionID: sessionID, dir: dir, entries: entries, err: err, openOverlay: ovID != 0, ovID: ovID, reqGen: reqGen}
	})
}

func (a *app) populateFilesOverlay(ov *listOverlay, sessionID, dir string, entries []wire.FileEntry) {
	absDir := sessionutil.WorkspaceAbsPath(dir)
	ov.title = "Files · " + absDir
	ov.hint = "Enter open/preview · i insert @path · Esc close"
	ov.loading = ""
	ov.busy = ""
	ov.viewer = nil
	ov.items = nil
	ov.sel = 0
	if absDir != "/" {
		parent := path.Dir(absDir)
		ov.items = append(ov.items, listItem{label: "../", value: parent, run: func(a *app) tea.Cmd {
			ov.reqGen++
			ov.beginBusy("Loading " + parent + "…")
			return a.fetchFilesForOverlay(sessionID, parent, ov.id, ov.reqGen)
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
				ov.reqGen++
				ov.beginBusy("Loading " + full + "…")
				return a.fetchFilesForOverlay(sessionID, full, ov.id, ov.reqGen)
			}})
		} else {
			ov.items = append(ov.items, listItem{label: entry.Name, value: fmt.Sprintf("%d B", entry.Size), run: func(a *app) tea.Cmd {
				tok := ov.beginBusy("Reading " + full + "…")
				ov.reqGen++
				gen := ov.reqGen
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
						a.endBusy(tok)
						lo, ok := a.ov.(*listOverlay)
						if !ok || lo.id != ov.id || lo.reqGen != gen || a.conv == nil || a.conv.id != sessionID {
							return nil
						}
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
				a.closeOverlayID(ov.id)
				a.flash("Inserted @"+insert, false)
				return nil, true
			}
		}
		return nil, false
	}
}

// ---------------------------------------------------------------- /tools

func (a *app) openToolsOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	ov := &listOverlay{
		kind:   ovTools,
		hint:   "Enter inspect diff/output · o load older history · Esc close",
		topics: topicSession,
		refresh: func(a *app, o *listOverlay) {
			if a.conv == nil {
				o.title = "Tools & History"
				o.items = nil
				return
			}
			steps := a.conv.allSteps()
			o.title = fmt.Sprintf("Tools & History (%d steps)", len(steps))
			o.items = nil
			if a.conv.hasOlder {
				o.items = append(o.items, listItem{label: "↑ Load older transcript history", value: "earlier turns", run: func(a *app) tea.Cmd {
					a.closeOverlayID(o.id)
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
				o.items = append(o.items, listItem{label: lbl, value: val, run: func(a *app) tea.Cmd {
					o.viewer = &textViewer{
						title: "Inspect · " + stRef.kind,
						lines: renderStep(stRef, false, max(40, a.w-2), prefs.WorkFull, a.frame),
					}
					return nil
				}})
			}
		},
		onKey: func(a *app, k tea.KeyPressMsg) (tea.Cmd, bool) {
			if k.String() == "o" && a.conv != nil && a.conv.hasOlder {
				a.ov = nil
				return a.loadOlder(), true
			}
			return nil, false
		},
	}
	a.openOverlay(ov)
	return nil
}

// ---------------------------------------------------------------- /projects

func (a *app) openProjectsOverlay() tea.Cmd {
	a.openOverlay(a.newProjectsOverlay())
	return a.loadProjects()
}

func (a *app) newProjectsOverlay() *listOverlay {
	return &listOverlay{
		kind:   ovProjects,
		title:  "Projects",
		hint:   "Enter manage · Esc close",
		topics: topicProjects,
		animating: func(a *app) bool {
			return !a.projectsLoaded && a.projectsLoading
		},
		headerFn: func(a *app, w int) []Line {
			if !a.projectsLoaded && a.projectsLoading {
				return []Line{{S("  "+Spinner[a.frame%len(Spinner)]+" Loading projects…", SMuted)}}
			}
			return nil
		},
		refresh: func(a *app, o *listOverlay) {
			o.items = []listItem{{label: "+ New project", run: func(a *app) tea.Cmd {
				o.input = &inputPrompt{
					label:  "New project name:",
					editor: Editor{SingleLine: true},
					submit: func(a *app, name string) tea.Cmd {
						if name == "" {
							return nil
						}
						tok := o.beginBusy("Creating project " + name + "…")
						return call(func(ctx context.Context) (*wire.Project, error) {
							return a.api.CreateProject(ctx, api.ProjectSettings{Name: name, Repositories: []wire.ProjectRepository{}})
						}, func(p *wire.Project, err error) tea.Msg {
							return doneMsg{say: "Created project " + name, err: err, reloadProjects: true, busy: tok}
						})
					},
				}
				return nil
			}}}
			for _, pr := range sessionutil.OpenProjects(a.projects) {
				pr := pr
				desc := "no default harness"
				if pr.Agent != nil {
					desc = strings.TrimSpace(pr.Agent.Agent + " " + pr.Agent.Model)
				}
				o.items = append(o.items, listItem{label: pr.Name, value: desc, run: func(a *app) tea.Cmd {
					a.pushOverlay(a.newProjectDetailOverlay(pr.ProjectID))
					return nil
				}})
			}
		},
	}
}

func (a *app) newProjectDetailOverlay(projectID string) *listOverlay {
	return &listOverlay{
		kind:   ovProjectDetail,
		hint:   "Enter select · Esc back",
		topics: topicProjects,
		refresh: func(a *app, o *listOverlay) {
			var found *wire.Project
			for _, p := range sessionutil.OpenProjects(a.projects) {
				if p.ProjectID == projectID {
					cp := p
					found = &cp
					break
				}
			}
			if found == nil {
				if o.parent != nil {
					o.dismiss(a)
				}
				return
			}
			pr := *found
			o.title = "Project · " + pr.Name
			o.items = []listItem{
				{label: "Environment & secrets", run: func(a *app) tea.Cmd {
					owner := api.EnvironmentOwner{Kind: "projects", ID: pr.ProjectID}
					a.pushOverlay(a.newEnvOverlay(owner, "Project env · "+pr.Name))
					return a.loadEnv(owner)
				}},
			}
			if pr.ProjectID != wire.DefaultProjectID {
				o.items = append(o.items,
					listItem{label: "Rename project", value: pr.Name, run: func(a *app) tea.Cmd {
						ed := Editor{SingleLine: true}
						ed.Insert(pr.Name)
						o.input = &inputPrompt{
							label: "Rename project:", editor: ed,
							submit: func(a *app, name string) tea.Cmd {
								if name == "" {
									return nil
								}
								in := api.SettingsOfProject(pr)
								in.Name = name
								tok := o.beginBusy("Renaming project…")
								return call(func(ctx context.Context) (*wire.Project, error) {
									return a.api.UpdateProject(ctx, pr.ProjectID, in)
								}, func(_ *wire.Project, err error) tea.Msg {
									return doneMsg{say: "Renamed project", err: err, reloadProjects: true, busy: tok}
								})
							},
						}
						return nil
					}},
					listItem{label: "Delete project", value: "sessions move to Default", danger: true, run: func(a *app) tea.Cmd {
						o.confirm = &confirmPrompt{
							question: "Delete project " + pr.Name + "? Sessions move to Default.",
							run: func(a *app) tea.Cmd {
								tok := o.beginBusy("Deleting project " + pr.Name + "…")
								return call(func(ctx context.Context) (struct{}, error) {
									return struct{}{}, a.api.DeleteProject(ctx, pr.ProjectID)
								}, func(_ struct{}, err error) tea.Msg {
									return effectMsg(func(a *app) tea.Cmd {
										a.endBusy(tok)
										if err != nil {
											a.flash(err.Error(), true)
											return nil
										}
										if lo, ok := a.ov.(*listOverlay); ok && lo.id == o.id {
											lo.dismiss(a)
										}
										a.flash("Deleted project "+pr.Name, false)
										return a.loadProjects()
									})
								})
							},
						}
						return nil
					}},
				)
			}
		},
	}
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
		ov.reqGen++
		gen := ov.reqGen
		ov.loading = "Loading usage…"
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			rep, err := a.api.Usage(ctx, days, tz)
			if err != nil {
				return effectMsg(func(a *app) tea.Cmd {
					lo, ok := a.ov.(*listOverlay)
					if !ok || lo.id != ov.id || lo.reqGen != gen {
						return nil
					}
					lo.loading = ""
					a.flash(err.Error(), true)
					return nil
				})
			}
			ws, err := a.api.WorkspaceUsage(ctx, days, tz)
			if err != nil {
				return effectMsg(func(a *app) tea.Cmd {
					lo, ok := a.ov.(*listOverlay)
					if !ok || lo.id != ov.id || lo.reqGen != gen {
						return nil
					}
					lo.loading = ""
					a.flash(err.Error(), true)
					return nil
				})
			}
			bal, _ := a.api.Billing(ctx)
			return effectMsg(func(a *app) tea.Cmd {
				lo, ok := a.ov.(*listOverlay)
				if !ok || lo.id != ov.id || lo.reqGen != gen {
					return nil
				}
				st.report, st.workspace, st.balance = rep, ws, bal
				lo.loading = ""
				return nil
			})
		}
	}
	ov = &listOverlay{
		kind:                  ovUsage,
		title:                 fmt.Sprintf("Usage · last %d days", st.days),
		hint:                  "←/→ range (7/30/90d) · Tab switch view · Esc close",
		loading:               "Loading usage…",
		allowKeysWhileLoading: true,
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
	a.openOverlay(ov)
	return load()
}

// ---------------------------------------------------------------- /billing

type billingPanelState struct {
	balance *wire.BillingAccount
	history []wire.BillingEntry
	loaded  bool
	loadErr string
}

func (a *app) openBillingOverlay() tea.Cmd {
	st := &billingPanelState{}
	var ov *listOverlay
	var reload func() tea.Cmd
	ov = &listOverlay{
		kind:    ovBilling,
		title:   "Billing & Credits",
		hint:    "Enter select · Esc close",
		loading: "Loading billing…",
		animating: func(a *app) bool {
			return !st.loaded
		},
		headerFn: func(a *app, w int) []Line {
			if st.loadErr != "" {
				return []Line{{S("  ✕ Could not load billing: "+st.loadErr, SDanger)}}
			}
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
		refresh: func(a *app, o *listOverlay) {
			o.items = []listItem{
				{label: "Buy credits (opens checkout in browser)", run: func(a *app) tea.Cmd {
					o.input = &inputPrompt{
						label:  "Amount in USD (e.g. 25):",
						editor: Editor{SingleLine: true},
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
							tok := o.beginBusy("Opening checkout…")
							return call(func(ctx context.Context) (*wire.Checkout, error) {
								return a.api.Checkout(ctx, sessionutil.RandomID("cli_", 8), cents, ver)
							}, func(ch *wire.Checkout, err error) tea.Msg {
								if err != nil {
									return doneMsg{err: err, busy: tok}
								}
								return doneMsg{say: "Checkout opened: " + ch.URL, openURL: ch.URL, busy: tok}
							})
						},
					}
					return nil
				}},
				{label: "View billing history", valueFn: func(a *app) string {
					if !st.loaded {
						return Spinner[a.frame%len(Spinner)] + " loading…"
					}
					if st.loadErr != "" {
						return "unavailable"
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
					o.viewer = &textViewer{title: "Billing history", lines: lines}
					return nil
				}},
			}
			if st.balance != nil && !st.balance.TermsAccepted {
				ver := st.balance.TermsVersion
				o.items = append(o.items, listItem{label: "Accept Terms of Service (" + ver + ")", run: func(a *app) tea.Cmd {
					tok := o.beginBusy("Accepting Terms of Service…")
					return call(func(ctx context.Context) (struct{}, error) {
						return struct{}{}, a.api.AcceptTerms(ctx, ver)
					}, func(_ struct{}, err error) tea.Msg {
						return effectMsg(func(a *app) tea.Cmd {
							a.endBusy(tok)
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
		},
	}
	reload = func() tea.Cmd {
		ov.reqGen++
		gen := ov.reqGen
		ov.loading = "Loading billing…"
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			bal, err := a.api.Billing(ctx)
			if err != nil {
				return effectMsg(func(a *app) tea.Cmd {
					lo, ok := a.ov.(*listOverlay)
					if !ok || lo.id != ov.id || lo.reqGen != gen {
						return nil
					}
					st.loaded = true
					st.loadErr = err.Error()
					lo.loading = ""
					lo.sync(a)
					a.flash(err.Error(), true)
					return nil
				})
			}
			hist, _ := a.api.BillingHistory(ctx, "")
			var entries []wire.BillingEntry
			if hist != nil {
				entries = hist.Entries
			}
			return effectMsg(func(a *app) tea.Cmd {
				lo, ok := a.ov.(*listOverlay)
				if !ok || lo.id != ov.id || lo.reqGen != gen {
					return nil
				}
				st.balance, st.history, st.loaded, st.loadErr = bal, entries, true, ""
				lo.loading = ""
				lo.sync(a)
				return nil
			})
		}
	}
	a.openOverlay(ov)
	return reload()
}

// ---------------------------------------------------------------- /account

type accountPanelState struct {
	github   *wire.GitHubAccount
	identity *wire.GitSettings
	loaded   bool
	loadErr  string
}

func (a *app) openAccountOverlay() tea.Cmd {
	st := &accountPanelState{}
	ov := &listOverlay{
		kind:    ovAccount,
		title:   "Account & Preferences",
		hint:    "Enter toggle/open · Esc close",
		loading: "Loading account info…",
		animating: func(a *app) bool {
			return !st.loaded
		},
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
		refresh: func(a *app, o *listOverlay) {
			enterMode := "Enter sends (Shift/Alt+Enter newline)"
			if a.prefs.Newline {
				enterMode = "Enter newline (Alt+Enter sends)"
			}
			o.items = []listItem{
				{label: "Theme", value: a.prefs.Theme + " (" + activeTheme + ")", run: func(a *app) tea.Cmd {
					prevTheme := activeTheme
					i := slices.Index(Themes, a.prefs.Theme)
					next := Themes[(i+1)%len(Themes)]
					a.updatePrefs(func(p *prefs.Prefs) { p.Theme = next })
					applyTheme(resolveTheme(a.prefs.Theme, a.terminalLight))
					o.sync(a)
					if activeTheme != prevTheme && a.conv != nil && a.conv.initialized {
						return a.resetScrollback(a.conv.id)
					}
					return nil
				}},
				{label: "Composer Enter key", value: enterMode, run: func(a *app) tea.Cmd {
					a.updatePrefs(func(p *prefs.Prefs) { p.Newline = !p.Newline })
					o.sync(a)
					return nil
				}},
				{label: "Tool output verbosity (Ctrl+T)", value: a.prefs.Work.String(), run: func(a *app) tea.Cmd {
					cmd := a.cycleWork()
					o.sync(a)
					return cmd
				}},
				{label: "GitHub", valueFn: func(a *app) string {
					if !st.loaded {
						return Spinner[a.frame%len(Spinner)] + " loading…"
					}
					if st.loadErr != "" {
						return "error loading status"
					}
					if st.github != nil && st.github.SignedIn {
						return "signed in as " + st.github.Login
					}
					return "signed out"
				}, run: func(a *app) tea.Cmd {
					tok := o.beginBusy("Starting GitHub sign-in…")
					return call(func(ctx context.Context) (*wire.GitHubLink, error) {
						return a.api.GitHubSignIn(ctx)
					}, func(l *wire.GitHubLink, err error) tea.Msg {
						if err != nil {
							return doneMsg{err: err, busy: tok}
						}
						return doneMsg{say: "Opened GitHub sign-in: " + l.URL, openURL: l.URL, busy: tok}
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
			}
		},
	}
	a.openOverlay(ov)
	ov.reqGen++
	gen := ov.reqGen
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		gh, err := a.api.GitHub(ctx)
		var id *wire.GitSettings
		if err == nil {
			id, _ = a.api.GitSettings(ctx)
		}
		return effectMsg(func(a *app) tea.Cmd {
			lo, ok := a.ov.(*listOverlay)
			if !ok || lo.id != ov.id || lo.reqGen != gen {
				return nil
			}
			st.loaded = true
			if err != nil {
				st.loadErr = err.Error()
			} else {
				st.github, st.identity = gh, id
			}
			lo.loading = ""
			lo.sync(a)
			return nil
		})
	}
}
