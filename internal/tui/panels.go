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

// ---------------------------------------------------------------- /settings

func (a *app) openSettingsOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	sid := a.conv.id
	a.openModal(&settingsModal{})
	return tea.Batch(a.loadSessionRepos(sid), a.loadEnv(api.EnvironmentOwner{Kind: "sessions", ID: sid}))
}

type settingsAction uint8

const (
	setContinueV2 settingsAction = iota
	setRename
	setMoveProject
	setRepos
	setEnv
	setWake
	setPublications
	setArchive
	setDelete
)

type settingsModal struct {
	nav    listNav
	pr     promptState
	busy   string
	reqGen uint64
}

func (m *settingsModal) Animating(a *app) bool {
	if m.busy != "" {
		return true
	}
	if a.conv == nil {
		return false
	}
	sid := a.conv.id
	sr := a.sessionRepos[sid]
	ev := a.envs["sessions/"+sid]
	return (sr != nil && !sr.loaded && sr.loading) || (ev != nil && ev.loading)
}

func (m *settingsModal) entries(a *app) ([]settingsAction, []modalRow) {
	if a.conv == nil {
		return nil, nil
	}
	s := a.conv.session
	sid := s.SessionID
	projName := wire.DefaultProjectName
	for _, p := range a.projects.data {
		if p.ProjectID == sessionutil.ProjectOf(s) {
			projName = p.Name
			break
		}
	}
	repoVal := "0 connected"
	if sr := a.sessionRepos[sid]; sr != nil {
		if !sr.loaded && sr.loading {
			repoVal = Spinner[a.frame%len(Spinner)] + " loading…"
		} else {
			repoVal = fmt.Sprintf("%d connected", len(sr.data))
		}
	}
	envVal := "—"
	if ev := a.envs["sessions/"+sid]; ev != nil {
		if ev.data != nil {
			envVal = fmt.Sprintf("%d vars", len(ev.data.Variables))
		} else if ev.loading {
			envVal = Spinner[a.frame%len(Spinner)] + " loading…"
		}
	}

	var acts []settingsAction
	var rows []modalRow
	if !s.IsV2() {
		acts = append(acts, setContinueV2)
		rows = append(rows, modalRow{label: "Continue in new v2 session", value: "migrates disk + transcript"})
	}
	acts = append(acts, setRename, setMoveProject, setRepos, setEnv, setWake, setPublications, setArchive, setDelete)
	rows = append(rows,
		modalRow{label: "Rename session", value: sessionTitle(s)},
		modalRow{label: "Move to project", value: projName},
		modalRow{label: "Git repositories", value: repoVal},
		modalRow{label: "Environment & secrets", value: envVal},
		modalRow{label: "Wake workspace VM", value: string(s.MachineStatus)},
		modalRow{label: "Published links", value: "share & manage"},
		modalRow{label: "Archive session", value: "erases workspace, keeps transcript", danger: true},
		modalRow{label: "Delete session", value: "permanent", danger: true},
	)
	return acts, rows
}

func (m *settingsModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if sm, ok := msg.(sessionMutatedMsg); ok {
		if m.reqGen != 0 && sm.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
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
	acts, _ := m.entries(a)
	if m.nav.key(ks, len(acts)) {
		return nil
	}
	if ks != "enter" || len(acts) == 0 {
		return nil
	}
	m.nav.clamp(len(acts))
	s := a.conv.session
	sid := s.SessionID
	switch acts[m.nav.sel] {
	case setContinueV2:
		a.closeModal(m)
		return a.continueCurrentSession()
	case setRename:
		m.pr.openInput("New session name:", s.Name, false, false, func(a *app, val string) tea.Cmd {
			if val == "" || a.conv == nil {
				return nil
			}
			live := a.conv.session
			st := api.SettingsOf(live)
			st.Name = val
			m.busy = "Renaming session…"
			m.reqGen = a.nextReqGen()
			gen := m.reqGen
			return call(func(ctx context.Context) (*wire.Session, error) {
				return a.api.UpdateSettings(ctx, live.SessionID, st)
			}, func(u *wire.Session, err error) tea.Msg {
				return sessionMutatedMsg{reqGen: gen, say: "Renamed session", err: err, session: u, relist: true}
			})
		})
	case setMoveProject:
		a.pushModal(&moveProjectModal{})
		if !a.projects.loaded {
			return a.loadProjects()
		}
	case setRepos:
		a.pushModal(&reposModal{sessionID: sid})
		var cmds []tea.Cmd
		if !a.repos.loaded {
			cmds = append(cmds, a.loadRepos())
		}
		if sr := a.sessionRepos[sid]; sr == nil || !sr.loaded {
			cmds = append(cmds, a.loadSessionRepos(sid))
		}
		return tea.Batch(cmds...)
	case setEnv:
		owner := api.EnvironmentOwner{Kind: "sessions", ID: sid}
		a.pushModal(&envModal{owner: owner, title: "Session env · " + sessionTitle(s)})
		return a.loadEnv(owner)
	case setWake:
		a.closeModal(m)
		return call(func(ctx context.Context) (struct{}, error) {
			return struct{}{}, a.api.Wake(ctx, sid)
		}, func(_ struct{}, err error) tea.Msg {
			return sessionMutatedMsg{say: "Waking workspace…", err: err, resync: true, relist: true}
		})
	case setPublications:
		return a.openPublicationsOverlay(sid, sessionTitle(s))
	case setArchive:
		m.pr.openConfirm("Archive "+sessionTitle(s)+"? Workspace disk is erased; transcript stays.", func(a *app) tea.Cmd {
			a.closeModal(m)
			return call(func(ctx context.Context) (*wire.Session, error) {
				return a.api.Archive(ctx, sid)
			}, func(u *wire.Session, err error) tea.Msg {
				return sessionMutatedMsg{say: "Session archived", err: err, session: u, relist: true}
			})
		})
	case setDelete:
		m.pr.openConfirm("Permanently delete "+sessionTitle(s)+" and its transcript?", func(a *app) tea.Cmd {
			a.closeModal(m)
			return call(func(ctx context.Context) (struct{}, error) {
				return struct{}{}, a.api.DeleteSession(ctx, sid)
			}, func(_ struct{}, err error) tea.Msg {
				return sessionDeletedMsg{sessionID: sid, err: err}
			})
		})
	}
	return nil
}

func (m *settingsModal) View(a *app, w, h int) []string {
	title := "Session settings"
	if a.conv != nil {
		title += " · " + sessionTitle(a.conv.session)
	}
	_, rows := m.entries(a)
	return renderModal(a, title, nil, m.busy, rows, &m.nav, &m.pr,
		"↑/↓ move · Enter select · Esc close", w, h)
}

// ---------------------------------------------------------------- move project

type moveProjectModal struct {
	nav listNav
}

func (m *moveProjectModal) Animating(a *app) bool {
	return !a.projects.loaded && a.projects.loading
}

func (m *moveProjectModal) Update(a *app, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	ks := k.String()
	if ks == "esc" {
		a.popModal()
		return nil
	}
	if a.conv == nil {
		return nil
	}
	ps := sessionutil.OpenProjects(a.projects.data)
	if m.nav.key(ks, len(ps)) {
		return nil
	}
	if ks == "enter" && len(ps) > 0 {
		m.nav.clamp(len(ps))
		pr := ps[m.nav.sel]
		sid := a.conv.id
		a.closeModals()
		return call(func(ctx context.Context) (*wire.Session, error) {
			return a.api.MoveSession(ctx, sid, pr.ProjectID)
		}, func(u *wire.Session, err error) tea.Msg {
			return sessionMutatedMsg{say: "Moved to " + pr.Name, err: err, session: u, relist: true}
		})
	}
	return nil
}

func (m *moveProjectModal) View(a *app, w, h int) []string {
	var status string
	if !a.projects.loaded && a.projects.loading {
		status = "Loading projects…"
	}
	var rows []modalRow
	if a.conv != nil {
		curPID := sessionutil.ProjectOf(a.conv.session)
		for _, pr := range sessionutil.OpenProjects(a.projects.data) {
			mark := ""
			if pr.ProjectID == curPID {
				mark = "current"
			}
			rows = append(rows, modalRow{label: pr.Name, value: mark})
		}
	}
	return renderModal(a, "Move to project", nil, status, rows, &m.nav, nil,
		"Enter move · Esc back", w, h)
}

// ---------------------------------------------------------------- session repos

type reposModal struct {
	sessionID string
	nav       listNav
	busy      string
	reqGen    uint64
}

func (m *reposModal) Animating(a *app) bool {
	sr := a.sessionRepos[m.sessionID]
	return m.busy != "" || a.repos.loading || (sr != nil && sr.loading)
}

func (m *reposModal) entries(a *app) ([]wire.SessionGitRepository, []api.Repository, []modalRow) {
	var attached []wire.SessionGitRepository
	if sr := a.sessionRepos[m.sessionID]; sr != nil {
		attached = sr.data
	}
	have := make(map[string]bool, len(attached))
	var rows []modalRow
	for _, r := range attached {
		have[strings.ToLower(r.CanonicalPath)] = true
		rows = append(rows, modalRow{label: "✓ " + r.CanonicalPath, value: "Enter to remove"})
	}
	var avail []api.Repository
	for _, r := range a.repos.data {
		if have[strings.ToLower(r.FullName)] {
			continue
		}
		avail = append(avail, r)
		rows = append(rows, modalRow{label: "+ " + r.FullName, value: "Enter to grant"})
	}
	return attached, avail, rows
}

func (m *reposModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if rm, ok := msg.(repoMutatedMsg); ok {
		if rm.sessionID != m.sessionID || (m.reqGen != 0 && rm.reqGen != m.reqGen) {
			return nil
		}
		m.busy = ""
		return nil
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
	attached, avail, rows := m.entries(a)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks != "enter" || len(rows) == 0 {
		return nil
	}
	m.nav.clamp(len(rows))
	sid := m.sessionID
	if m.nav.sel < len(attached) {
		repo := attached[m.nav.sel]
		m.busy = "Removing " + repo.CanonicalPath + "…"
		m.reqGen = a.nextReqGen()
		gen := m.reqGen
		return call(func(ctx context.Context) (struct{}, error) {
			return struct{}{}, a.api.RemoveRepository(ctx, sid, repo)
		}, func(_ struct{}, err error) tea.Msg {
			return repoMutatedMsg{reqGen: gen, sessionID: sid, say: "Removed " + repo.CanonicalPath, err: err}
		})
	}
	repo := avail[m.nav.sel-len(attached)]
	m.busy = "Granting " + repo.FullName + "…"
	m.reqGen = a.nextReqGen()
	gen := m.reqGen
	return call(func(ctx context.Context) (struct{}, error) {
		return struct{}{}, a.api.AddRepository(ctx, sid, repo.SourceID, repo.FullName)
	}, func(_ struct{}, err error) tea.Msg {
		return repoMutatedMsg{reqGen: gen, sessionID: sid, say: "Granted " + repo.FullName, err: err}
	})
}

func (m *reposModal) View(a *app, w, h int) []string {
	title := "Git repositories"
	if a.conv != nil && a.conv.id == m.sessionID {
		title += " · " + sessionTitle(a.conv.session)
	}
	attached, _, rows := m.entries(a)
	sr := a.sessionRepos[m.sessionID]
	status := m.busy
	if status == "" && (a.repos.loading || (sr != nil && sr.loading)) {
		status = "Loading GitHub repositories…"
	}
	var header []Line
	if status == "" && a.repos.err != "" {
		header = []Line{{S("  ✕ Could not load repositories: "+a.repos.err, SDanger)}}
	} else if status == "" && a.repos.loaded && len(attached) == 0 && len(a.repos.data) == 0 {
		header = []Line{{S("  No GitHub repositories connected. Connect via barad git login.", SFaint)}}
	}
	return renderModal(a, title, header, status, rows, &m.nav, nil,
		"Enter add/remove · Esc back", w, h)
}

// ---------------------------------------------------------------- env vars

type envModal struct {
	owner  api.EnvironmentOwner
	title  string
	nav    listNav
	pr     promptState
	busy   string
	reqGen uint64
}

func (m *envModal) key() string { return m.owner.Kind + "/" + m.owner.ID }

func (m *envModal) Animating(a *app) bool {
	ev := a.envs[m.key()]
	return m.busy != "" || (ev != nil && ev.loading)
}

func (m *envModal) vars(a *app) ([]wire.EnvironmentVariable, []modalRow) {
	rows := []modalRow{
		{label: "+ Add variable (KEY=VALUE)"},
		{label: "+ Add secret variable (KEY=VALUE)"},
	}
	var vars []wire.EnvironmentVariable
	if ev := a.envs[m.key()]; ev != nil && ev.data != nil {
		vars = ev.data.Variables
		for _, v := range vars {
			val := v.Value
			if v.Secret {
				val = "(secret)"
			}
			rows = append(rows, modalRow{label: v.Name, value: val + " · Enter removes", danger: true})
		}
	}
	return vars, rows
}

func (m *envModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if em, ok := msg.(envLoadedMsg); ok && em.key == m.key() {
		if em.saved && (m.reqGen == 0 || em.reqGen == m.reqGen) {
			m.busy = ""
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
	vars, rows := m.vars(a)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks != "enter" {
		return nil
	}
	m.nav.clamp(len(rows))
	switch m.nav.sel {
	case 0, 1:
		secret := m.nav.sel == 1
		lbl := "Enter NAME=VALUE:"
		if secret {
			lbl = "Enter NAME=VALUE (stored as secret):"
		}
		m.pr.openInput(lbl, "", secret, false, func(a *app, val string) tea.Cmd {
			name, v, ok := strings.Cut(val, "=")
			if !ok || strings.TrimSpace(name) == "" {
				a.flash("Use NAME=VALUE format", true)
				return nil
			}
			m.busy = "Saving variables…"
			m.reqGen = a.nextReqGen()
			return a.mutateEnv(m.owner, m.reqGen, []wire.EnvironmentVariable{{Name: strings.TrimSpace(name), Value: v, Secret: secret}}, nil)
		})
	default:
		vr := vars[m.nav.sel-2]
		m.pr.openConfirm("Remove variable "+vr.Name+"?", func(a *app) tea.Cmd {
			m.busy = "Removing " + vr.Name + "…"
			m.reqGen = a.nextReqGen()
			return a.mutateEnv(m.owner, m.reqGen, nil, []string{vr.Name})
		})
	}
	return nil
}

func (m *envModal) View(a *app, w, h int) []string {
	_, rows := m.vars(a)
	status := m.busy
	if status == "" {
		if ev := a.envs[m.key()]; ev != nil && ev.loading {
			status = "Loading variables…"
		}
	}
	return renderModal(a, m.title, nil, status, rows, &m.nav, &m.pr,
		"Enter to edit/remove · Esc back", w, h)
}

func (a *app) mutateEnv(owner api.EnvironmentOwner, reqGen uint64, set []wire.EnvironmentVariable, remove []string) tea.Cmd {
	return call(func(ctx context.Context) (*wire.EnvironmentView, error) {
		cur, err := a.api.Environment(ctx, owner)
		if err != nil {
			return nil, err
		}
		return a.api.ChangeEnvironment(ctx, owner, wire.EnvironmentMutation{
			ExpectedRevision: cur.Revision, SetVariables: set, RemoveVariables: remove,
		})
	}, func(view *wire.EnvironmentView, err error) tea.Msg {
		return envLoadedMsg{reqGen: reqGen, key: owner.Kind + "/" + owner.ID, view: view, err: err, saved: true}
	})
}

// ---------------------------------------------------------------- publications

type publicationsLoadedMsg struct {
	gen  uint64
	pubs []api.Publication
	err  error
}

type publicationsModal struct {
	sessionID string
	title     string
	pubs      []api.Publication
	loaded    bool
	loading   string
	busy      string
	reqGen    uint64
	nav       listNav
	pr        promptState
}

func (a *app) openPublicationsOverlay(sessionID, titleSuffix string) tea.Cmd {
	gen := a.nextReqGen()
	m := &publicationsModal{
		sessionID: sessionID,
		title:     "Published links · " + titleSuffix,
		loading:   "Loading published links…",
		reqGen:    gen,
	}
	a.pushModal(m)
	return call(func(ctx context.Context) ([]api.Publication, error) {
		return a.api.Publications(ctx, sessionID)
	}, func(list []api.Publication, err error) tea.Msg {
		return publicationsLoadedMsg{gen: gen, pubs: list, err: err}
	})
}

func (m *publicationsModal) Animating(*app) bool { return m.busy != "" || m.loading != "" }

func (m *publicationsModal) rows() []modalRow {
	if !m.loaded {
		return nil
	}
	rows := []modalRow{{label: "+ Publish transcript link", value: "read-only snapshot"}}
	for _, p := range m.pubs {
		lbl := p.Source
		if lbl == "" {
			lbl = p.ID
		}
		rows = append(rows, modalRow{label: lbl + "  (" + p.ID + ")", value: p.URL})
	}
	return rows
}

func (m *publicationsModal) Update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case publicationsLoadedMsg:
		if msg.gen != m.reqGen {
			return nil
		}
		m.loading = ""
		m.busy = ""
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return nil
		}
		m.pubs = msg.pubs
		m.loaded = true
		return nil
	case sharePublishedMsg:
		if msg.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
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
	if m.busy != "" || !m.loaded {
		return nil
	}
	rows := m.rows()
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	m.nav.clamp(len(rows))
	switch ks {
	case "d":
		if m.nav.sel >= 1 && m.nav.sel-1 < len(m.pubs) {
			pub := m.pubs[m.nav.sel-1]
			m.pr.openConfirm("Unpublish "+pub.ID+" ("+pub.URL+")? Its link will stop working.", func(a *app) tea.Cmd {
				m.busy = "Unpublishing " + pub.ID + "…"
				m.reqGen = a.nextReqGen()
				gen := m.reqGen
				sid := m.sessionID
				return call(func(ctx context.Context) ([]api.Publication, error) {
					if err := a.api.DeletePublication(ctx, sid, pub.ID); err != nil {
						return nil, err
					}
					return a.api.Publications(ctx, sid)
				}, func(next []api.Publication, err error) tea.Msg {
					return publicationsLoadedMsg{gen: gen, pubs: next, err: err}
				})
			})
		}
	case "enter":
		if m.nav.sel == 0 {
			m.busy = "Publishing share link…"
			m.reqGen = a.nextReqGen()
			gen := m.reqGen
			sid := m.sessionID
			return call(func(ctx context.Context) (*api.Share, error) {
				return a.api.Share(ctx, sid)
			}, func(sh *api.Share, err error) tea.Msg {
				url := ""
				if sh != nil {
					url = sh.URL
				}
				return sharePublishedMsg{reqGen: gen, url: url, err: err}
			})
		}
		pub := m.pubs[m.nav.sel-1]
		a.openURLFlash(pub.URL, "Opened "+pub.URL)
	}
	return nil
}

func (m *publicationsModal) View(a *app, w, h int) []string {
	status := m.busy
	if status == "" {
		status = m.loading
	}
	return renderModal(a, m.title, nil, status, m.rows(), &m.nav, &m.pr,
		"Enter open/publish · d unpublish · Esc back", w, h)
}

// ---------------------------------------------------------------- /files

type fileReadMsg struct {
	sessionID string
	path      string
	reqGen    uint64
	content   string
	err       error
}

type filesModal struct {
	sessionID string
	dir       string
	entries   []wire.FileEntry
	loaded    bool
	loading   string
	busy      string
	reqGen    uint64
	nav       listNav
	pr        promptState
}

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
	gen := a.nextReqGen()
	m := &filesModal{
		sessionID: a.conv.id,
		dir:       absDir,
		loading:   "Loading " + absDir + "…",
		reqGen:    gen,
	}
	a.openModal(m)
	return a.fetchFilesForModal(a.conv.id, absDir, gen)
}

func (a *app) fetchFiles(sessionID, dir string) tea.Cmd {
	return a.fetchFilesForModal(sessionID, dir, 0)
}

func (a *app) fetchFilesForModal(sessionID, dir string, reqGen uint64) tea.Cmd {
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
		return filesLoadedMsg{sessionID: sessionID, dir: dir, entries: entries, err: err, reqGen: reqGen}
	})
}

func (m *filesModal) Animating(*app) bool { return m.busy != "" || m.loading != "" }

func (m *filesModal) populate(dir string, entries []wire.FileEntry) {
	sorted := slices.Clone(entries)
	sort.Slice(sorted, func(i, j int) bool {
		if (sorted[i].Type == "directory") != (sorted[j].Type == "directory") {
			return sorted[i].Type == "directory"
		}
		return sorted[i].Name < sorted[j].Name
	})
	m.dir = sessionutil.WorkspaceAbsPath(dir)
	m.entries = sorted
	m.loaded = true
	m.loading = ""
	m.busy = ""
	m.pr.viewer = nil
	m.nav.sel = 0
}

func (m *filesModal) rows() []modalRow {
	if !m.loaded {
		return nil
	}
	var rows []modalRow
	if m.dir != "/" {
		rows = append(rows, modalRow{label: "../", value: path.Dir(m.dir)})
	}
	for _, e := range m.entries {
		if e.Type == "directory" {
			rows = append(rows, modalRow{label: e.Name + "/", value: "dir"})
		} else {
			rows = append(rows, modalRow{label: e.Name, value: fmt.Sprintf("%d B", e.Size)})
		}
	}
	return rows
}

func (m *filesModal) Update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case filesLoadedMsg:
		if msg.reqGen == 0 || msg.sessionID != m.sessionID || msg.reqGen != m.reqGen {
			return nil
		}
		m.loading = ""
		m.busy = ""
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			if !m.loaded {
				a.closeModal(m)
			}
			return nil
		}
		m.populate(msg.dir, msg.entries)
		return nil
	case fileReadMsg:
		if msg.sessionID != m.sessionID || msg.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return nil
		}
		m.pr.openViewer("File · "+msg.path, codeLines(msg.content, filepath.Ext(msg.path), max(30, a.w-4)))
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
	if m.busy != "" || !m.loaded {
		return nil
	}
	rows := m.rows()
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if len(rows) == 0 {
		return nil
	}
	m.nav.clamp(len(rows))
	hasParent := m.dir != "/"
	switch ks {
	case "i":
		name := strings.TrimSuffix(rows[m.nav.sel].label, "/")
		if name != ".." {
			full := path.Join(m.dir, name)
			insert := strings.TrimPrefix(full, "/workspace/")
			a.comp.Insert("@" + insert + " ")
			a.closeModal(m)
			a.flash("Inserted @"+insert, false)
		}
	case "enter":
		if hasParent && m.nav.sel == 0 {
			parent := path.Dir(m.dir)
			m.reqGen = a.nextReqGen()
			m.busy = "Loading " + parent + "…"
			return a.fetchFilesForModal(m.sessionID, parent, m.reqGen)
		}
		idx := m.nav.sel
		if hasParent {
			idx--
		}
		entry := m.entries[idx]
		full := path.Join(m.dir, entry.Name)
		if entry.Type == "directory" {
			m.reqGen = a.nextReqGen()
			m.busy = "Loading " + full + "…"
			return a.fetchFilesForModal(m.sessionID, full, m.reqGen)
		}
		m.reqGen = a.nextReqGen()
		gen := m.reqGen
		sid := m.sessionID
		m.busy = "Reading " + full + "…"
		return call(func(ctx context.Context) (string, error) {
			rc, err := a.api.ReadFile(ctx, sid, full, 32768)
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
			return fileReadMsg{sessionID: sid, path: full, reqGen: gen, content: content, err: err}
		})
	}
	return nil
}

func (m *filesModal) View(a *app, w, h int) []string {
	status := m.busy
	if status == "" {
		status = m.loading
	}
	hint := "Esc cancel"
	if m.loaded {
		hint = "Enter open/preview · i insert @path · Esc close"
	}
	return renderModal(a, "Files · "+m.dir, nil, status, m.rows(), &m.nav, &m.pr, hint, w, h)
}

// ---------------------------------------------------------------- /tools

func (a *app) openToolsOverlay() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	a.openModal(&toolsModal{})
	return nil
}

type toolsModal struct {
	nav listNav
	pr  promptState
}

func (m *toolsModal) Animating(*app) bool { return false }

func (m *toolsModal) entries(a *app) (hasOlder bool, steps []*step, rows []modalRow) {
	if a.conv == nil {
		return false, nil, nil
	}
	all := a.conv.allSteps()
	hasOlder = a.conv.hasOlder
	if hasOlder {
		rows = append(rows, modalRow{label: "↑ Load older transcript history", value: "earlier turns"})
	}
	for i := len(all) - 1; i >= 0; i-- {
		s := all[i]
		steps = append(steps, s)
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
		rows = append(rows, modalRow{label: lbl, value: val})
	}
	return hasOlder, steps, rows
}

func (m *toolsModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if cmd, handled := m.pr.update(a, msg, false); handled {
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
	if ks == "o" && a.conv != nil && a.conv.hasOlder {
		a.closeModal(m)
		return a.loadOlder()
	}
	hasOlder, steps, rows := m.entries(a)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks == "enter" && len(rows) > 0 {
		m.nav.clamp(len(rows))
		if hasOlder && m.nav.sel == 0 {
			a.closeModal(m)
			return a.loadOlder()
		}
		idx := m.nav.sel
		if hasOlder {
			idx--
		}
		st := steps[idx]
		m.pr.openViewer("Inspect · "+st.kind, renderStep(st, false, max(40, a.w-2), prefs.WorkFull, a.frame))
	}
	return nil
}

func (m *toolsModal) View(a *app, w, h int) []string {
	_, steps, rows := m.entries(a)
	title := "Tools & History"
	if a.conv != nil {
		title = fmt.Sprintf("Tools & History (%d steps)", len(steps))
	}
	return renderModal(a, title, nil, "", rows, &m.nav, &m.pr,
		"Enter inspect diff/output · o load older history · Esc close", w, h)
}

// ---------------------------------------------------------------- /projects

func (a *app) openProjectsOverlay() tea.Cmd {
	a.openModal(&projectsModal{})
	return a.loadProjects()
}

type projectsModal struct {
	nav    listNav
	pr     promptState
	busy   string
	reqGen uint64
}

func (m *projectsModal) Animating(a *app) bool {
	return m.busy != "" || (!a.projects.loaded && a.projects.loading)
}

func (m *projectsModal) entries(a *app) ([]wire.Project, []modalRow) {
	ps := sessionutil.OpenProjects(a.projects.data)
	rows := make([]modalRow, 0, len(ps)+1)
	rows = append(rows, modalRow{label: "+ New project"})
	for _, pr := range ps {
		desc := "no default harness"
		if pr.Agent != nil {
			desc = strings.TrimSpace(pr.Agent.Agent + " " + pr.Agent.Model)
		}
		rows = append(rows, modalRow{label: pr.Name, value: desc})
	}
	return ps, rows
}

func (m *projectsModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if pm, ok := msg.(projectMutatedMsg); ok {
		if m.reqGen != 0 && pm.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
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
	ps, rows := m.entries(a)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks != "enter" {
		return nil
	}
	m.nav.clamp(len(rows))
	if m.nav.sel == 0 {
		m.pr.openInput("New project name:", "", false, false, func(a *app, name string) tea.Cmd {
			if name == "" {
				return nil
			}
			m.busy = "Creating project " + name + "…"
			m.reqGen = a.nextReqGen()
			gen := m.reqGen
			return call(func(ctx context.Context) (*wire.Project, error) {
				return a.api.CreateProject(ctx, api.ProjectSettings{Name: name, Repositories: []wire.ProjectRepository{}})
			}, func(_ *wire.Project, err error) tea.Msg {
				return projectMutatedMsg{reqGen: gen, say: "Created project " + name, err: err}
			})
		})
		return nil
	}
	a.pushModal(&projectDetailModal{projectID: ps[m.nav.sel-1].ProjectID})
	return nil
}

func (m *projectsModal) View(a *app, w, h int) []string {
	_, rows := m.entries(a)
	status := m.busy
	if status == "" && !a.projects.loaded && a.projects.loading {
		status = "Loading projects…"
	}
	return renderModal(a, "Projects", nil, status, rows, &m.nav, &m.pr,
		"Enter manage · Esc close", w, h)
}

type projectDetailModal struct {
	projectID string
	nav       listNav
	pr        promptState
	busy      string
	reqGen    uint64
}

func (m *projectDetailModal) Animating(*app) bool { return m.busy != "" }

func (m *projectDetailModal) find(a *app) *wire.Project {
	for _, p := range sessionutil.OpenProjects(a.projects.data) {
		if p.ProjectID == m.projectID {
			cp := p
			return &cp
		}
	}
	return nil
}

func (m *projectDetailModal) rows(pr *wire.Project) []modalRow {
	if pr == nil {
		return nil
	}
	rows := []modalRow{{label: "Environment & secrets"}}
	if pr.ProjectID != wire.DefaultProjectID {
		rows = append(rows,
			modalRow{label: "Rename project", value: pr.Name},
			modalRow{label: "Delete project", value: "sessions move to Default", danger: true},
		)
	}
	return rows
}

func (m *projectDetailModal) Update(a *app, msg tea.Msg) tea.Cmd {
	if pm, ok := msg.(projectMutatedMsg); ok {
		if m.reqGen != 0 && pm.reqGen != m.reqGen {
			return nil
		}
		m.busy = ""
		if pm.err == nil && pm.deletedID == m.projectID {
			a.popModal()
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
	pr := m.find(a)
	if pr == nil {
		a.popModal()
		return nil
	}
	rows := m.rows(pr)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks != "enter" {
		return nil
	}
	m.nav.clamp(len(rows))
	switch m.nav.sel {
	case 0:
		owner := api.EnvironmentOwner{Kind: "projects", ID: pr.ProjectID}
		a.pushModal(&envModal{owner: owner, title: "Project env · " + pr.Name})
		return a.loadEnv(owner)
	case 1:
		proj := *pr
		m.pr.openInput("Rename project:", proj.Name, false, false, func(a *app, name string) tea.Cmd {
			if name == "" {
				return nil
			}
			in := api.SettingsOfProject(proj)
			in.Name = name
			m.busy = "Renaming project…"
			m.reqGen = a.nextReqGen()
			gen := m.reqGen
			return call(func(ctx context.Context) (*wire.Project, error) {
				return a.api.UpdateProject(ctx, proj.ProjectID, in)
			}, func(_ *wire.Project, err error) tea.Msg {
				return projectMutatedMsg{reqGen: gen, say: "Renamed project", err: err}
			})
		})
	case 2:
		proj := *pr
		m.pr.openConfirm("Delete project "+proj.Name+"? Sessions move to Default.", func(a *app) tea.Cmd {
			m.busy = "Deleting project " + proj.Name + "…"
			m.reqGen = a.nextReqGen()
			gen := m.reqGen
			return call(func(ctx context.Context) (struct{}, error) {
				return struct{}{}, a.api.DeleteProject(ctx, proj.ProjectID)
			}, func(_ struct{}, err error) tea.Msg {
				return projectMutatedMsg{reqGen: gen, say: "Deleted project " + proj.Name, err: err, deletedID: proj.ProjectID}
			})
		})
	}
	return nil
}

func (m *projectDetailModal) View(a *app, w, h int) []string {
	pr := m.find(a)
	title := "Project"
	if pr != nil {
		title = "Project · " + pr.Name
	}
	return renderModal(a, title, nil, m.busy, m.rows(pr), &m.nav, &m.pr,
		"Enter select · Esc back", w, h)
}

// ---------------------------------------------------------------- /usage

type usageLoadedMsg struct {
	gen       uint64
	report    *wire.UsageReport
	workspace *wire.WorkspaceUsage
	balance   *wire.BillingAccount
	err       error
}

type usageModal struct {
	days      int
	tab       int
	reqGen    uint64
	loading   string
	report    *wire.UsageReport
	workspace *wire.WorkspaceUsage
	balance   *wire.BillingAccount
}

func (a *app) openUsageOverlay() tea.Cmd {
	m := &usageModal{days: 30}
	a.openModal(m)
	return m.load(a)
}

func (m *usageModal) Animating(*app) bool { return m.loading != "" }

func (m *usageModal) load(a *app) tea.Cmd {
	days := m.days
	tz := sessionutil.TimeZone()
	m.reqGen = a.nextReqGen()
	gen := m.reqGen
	m.loading = "Loading usage…"
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rep, err := a.api.Usage(ctx, days, tz)
		if err != nil {
			return usageLoadedMsg{gen: gen, err: err}
		}
		ws, err := a.api.WorkspaceUsage(ctx, days, tz)
		if err != nil {
			return usageLoadedMsg{gen: gen, err: err}
		}
		bal, _ := a.api.Billing(ctx)
		return usageLoadedMsg{gen: gen, report: rep, workspace: ws, balance: bal}
	}
}

func (m *usageModal) Update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case usageLoadedMsg:
		if msg.gen != m.reqGen {
			return nil
		}
		m.loading = ""
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return nil
		}
		m.report, m.workspace, m.balance = msg.report, msg.workspace, msg.balance
		return nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			a.popModal()
		case "tab":
			m.tab = 1 - m.tab
		case "left", "right":
			ranges := []int{7, 30, 90}
			i := slices.Index(ranges, m.days)
			if i < 0 {
				i = 1
			}
			if msg.String() == "left" {
				i = max(0, i-1)
			} else {
				i = min(len(ranges)-1, i+1)
			}
			if ranges[i] != m.days {
				m.days = ranges[i]
				m.report, m.workspace = nil, nil
				return m.load(a)
			}
		}
	}
	return nil
}

func (m *usageModal) View(a *app, w, h int) []string {
	var header []Line
	if m.report != nil && m.workspace != nil {
		bal := "—"
		if m.balance != nil {
			bal = sessionutil.Money(m.balance.BalanceUSDNanos)
		}
		t, r := m.workspace.Totals, m.report.Totals
		header = []Line{
			{S("  Compute:   ", SMuted), S(sessionutil.Money(t.ChargedUSDNanos), SText.Bold(true)), S(fmt.Sprintf("  (%dh %02dm · %d runs · %s balance)", t.BilledMinutes/60, t.BilledMinutes%60, t.Runs, bal), SFaint)},
			{S("  Inference: ", SMuted), S(sessionutil.Tokens(r.ProcessedTokens)+" tokens", SText.Bold(true)), S(fmt.Sprintf("  (%s API equiv)", sessionutil.Money(r.APIEquivalentCost.Nanodollars())), SFaint)},
		}
		if m.tab == 0 {
			header = append(header, Line{S("  By model (Tab for sessions):", SFaint)})
			for i, b := range m.report.Models {
				if i >= 6 {
					break
				}
				header = append(header, spread(
					Line{S("    "+b.Model, SSec)},
					Line{S(sessionutil.Tokens(b.Metrics.ProcessedTokens)+" tok · "+sessionutil.Money(b.Metrics.APIEquivalentCost.Nanodollars()), SFaint)}, w))
			}
		} else {
			header = append(header, Line{S("  By session (Tab for models):", SFaint)})
			for i, ws := range m.workspace.Workspaces {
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
				header = append(header, spread(
					Line{S("    "+ansi.Truncate(name, max(12, w/2), "…"), SSec)},
					Line{S(fmt.Sprintf("%dm · %s", ws.BilledMinutes, sessionutil.Money(ws.ChargedUSDNanos)), SFaint)}, w))
			}
		}
	}
	return renderModal(a, fmt.Sprintf("Usage · last %d days", m.days), header, m.loading, nil, nil, nil,
		"←/→ range (7/30/90d) · Tab switch view · Esc close", w, h)
}

// ---------------------------------------------------------------- /billing

type billingLoadedMsg struct {
	gen     uint64
	balance *wire.BillingAccount
	history []wire.BillingEntry
	err     error
}

type termsAcceptedMsg struct {
	reqGen uint64
	err    error
}

type billingModal struct {
	balance *wire.BillingAccount
	history []wire.BillingEntry
	loaded  bool
	loadErr string
	loadGen uint64
	busyGen uint64
	loading string
	busy    string
	nav     listNav
	pr      promptState
}

func (a *app) openBillingOverlay() tea.Cmd {
	m := &billingModal{}
	a.openModal(m)
	return m.load(a)
}

func (m *billingModal) Animating(*app) bool {
	return m.busy != "" || m.loading != "" || !m.loaded
}

func (m *billingModal) load(a *app) tea.Cmd {
	m.loadGen = a.nextReqGen()
	gen := m.loadGen
	m.loading = "Loading billing…"
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		bal, err := a.api.Billing(ctx)
		if err != nil {
			return billingLoadedMsg{gen: gen, err: err}
		}
		hist, _ := a.api.BillingHistory(ctx, "")
		var entries []wire.BillingEntry
		if hist != nil {
			entries = hist.Entries
		}
		return billingLoadedMsg{gen: gen, balance: bal, history: entries}
	}
}

func (m *billingModal) rows(a *app) []modalRow {
	histVal := fmt.Sprintf("%d entries", len(m.history))
	if !m.loaded {
		histVal = Spinner[a.frame%len(Spinner)] + " loading…"
	} else if m.loadErr != "" {
		histVal = "unavailable"
	}
	rows := []modalRow{
		{label: "Buy credits (opens checkout in browser)"},
		{label: "View billing history", value: histVal},
	}
	if m.balance != nil && !m.balance.TermsAccepted {
		rows = append(rows, modalRow{label: "Accept Terms of Service (" + m.balance.TermsVersion + ")"})
	}
	return rows
}

func (m *billingModal) Update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case billingLoadedMsg:
		if msg.gen != m.loadGen {
			return nil
		}
		m.loading = ""
		m.loaded = true
		if msg.err != nil {
			m.loadErr = msg.err.Error()
			a.flash(msg.err.Error(), true)
			return nil
		}
		m.balance, m.history, m.loadErr = msg.balance, msg.history, ""
		return nil
	case openURLMsg:
		if m.busyGen == 0 || msg.reqGen != m.busyGen {
			return nil
		}
		m.busy = ""
		return nil
	case termsAcceptedMsg:
		if m.busyGen == 0 || msg.reqGen != m.busyGen {
			return nil
		}
		m.busy = ""
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return nil
		}
		a.flash("Terms accepted", false)
		return m.load(a)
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
	rows := m.rows(a)
	if m.nav.key(ks, len(rows)) {
		return nil
	}
	if ks != "enter" {
		return nil
	}
	m.nav.clamp(len(rows))
	switch m.nav.sel {
	case 0:
		m.pr.openInput("Amount in USD (e.g. 25):", "", false, false, func(a *app, val string) tea.Cmd {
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
			if m.balance != nil {
				ver = m.balance.TermsVersion
			}
			m.busy = "Opening checkout…"
			m.busyGen = a.nextReqGen()
			gen := m.busyGen
			return call(func(ctx context.Context) (*wire.Checkout, error) {
				return a.api.Checkout(ctx, sessionutil.RandomID("cli_", 8), cents, ver)
			}, func(ch *wire.Checkout, err error) tea.Msg {
				url := ""
				if ch != nil {
					url = ch.URL
				}
				return openURLMsg{reqGen: gen, url: url, say: "Checkout opened: " + url, err: err}
			})
		})
	case 1:
		var lines []Line
		for _, e := range m.history {
			lines = append(lines, Line{
				S(PadRight(e.EffectiveAt.Local().Format("2 Jan 15:04"), 14), SFaint),
				S(PadRight(e.Kind, 20), SSec),
				S(sessionutil.Money(e.AmountUSDNanos), SText),
			})
		}
		if len(lines) == 0 {
			lines = []Line{{S("No billing entries yet.", SFaint)}}
		}
		m.pr.openViewer("Billing history", lines)
	case 2:
		if m.balance != nil {
			ver := m.balance.TermsVersion
			m.busy = "Accepting Terms of Service…"
			m.busyGen = a.nextReqGen()
			gen := m.busyGen
			return call(func(ctx context.Context) (struct{}, error) {
				return struct{}{}, a.api.AcceptTerms(ctx, ver)
			}, func(_ struct{}, err error) tea.Msg {
				return termsAcceptedMsg{reqGen: gen, err: err}
			})
		}
	}
	return nil
}

func (m *billingModal) View(a *app, w, h int) []string {
	var header []Line
	if m.loadErr != "" {
		header = []Line{{S("  ✕ Could not load billing: "+m.loadErr, SDanger)}}
	} else if m.balance != nil {
		terms := "accepted (" + m.balance.TermsVersion + ")"
		if !m.balance.TermsAccepted {
			terms = "not accepted"
		}
		header = []Line{
			{S("  Balance: ", SMuted), S(sessionutil.Money(m.balance.BalanceUSDNanos), SOk.Bold(true)), S("  ·  rate "+sessionutil.Money(m.balance.WorkspaceRateUSDNanosPerHour)+"/hr awake", SFaint)},
			{S("  Terms:   ", SMuted), S(terms, SSec)},
		}
	}
	status := m.busy
	if status == "" {
		status = m.loading
	}
	return renderModal(a, "Billing & Credits", header, status, m.rows(a), &m.nav, &m.pr,
		"Enter select · Esc close", w, h)
}

// ---------------------------------------------------------------- /account

type accountLoadedMsg struct {
	gen      uint64
	github   *wire.GitHubAccount
	identity *wire.GitSettings
	err      error
}

type accountModal struct {
	github   *wire.GitHubAccount
	identity *wire.GitSettings
	loaded   bool
	loadErr  string
	loadGen  uint64
	busyGen  uint64
	loading  string
	busy     string
	nav      listNav
}

func (a *app) openAccountOverlay() tea.Cmd {
	gen := a.nextReqGen()
	m := &accountModal{loading: "Loading account info…", loadGen: gen}
	a.openModal(m)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		gh, err := a.api.GitHub(ctx)
		var id *wire.GitSettings
		if err == nil {
			id, _ = a.api.GitSettings(ctx)
		}
		return accountLoadedMsg{gen: gen, github: gh, identity: id, err: err}
	}
}

func (m *accountModal) Animating(*app) bool {
	return m.busy != "" || m.loading != "" || !m.loaded
}

func (m *accountModal) rows(a *app) []modalRow {
	enterMode := "Enter sends (Shift/Alt+Enter newline)"
	if a.prefs.Newline {
		enterMode = "Enter newline (Alt+Enter sends)"
	}
	ghVal := "signed out"
	if !m.loaded {
		ghVal = Spinner[a.frame%len(Spinner)] + " loading…"
	} else if m.loadErr != "" {
		ghVal = "error loading status"
	} else if m.github != nil && m.github.SignedIn {
		ghVal = "signed in as " + m.github.Login
	}
	idVal := "—"
	if !m.loaded {
		idVal = Spinner[a.frame%len(Spinner)] + " loading…"
	} else if m.identity != nil {
		idVal, _ = api.Identity(*m.identity)
	}
	return []modalRow{
		{label: "Theme", value: a.prefs.Theme + " (" + activeTheme + ")"},
		{label: "Composer Enter key", value: enterMode},
		{label: "Tool output verbosity (Ctrl+T)", value: a.prefs.Work.String()},
		{label: "GitHub", value: ghVal},
		{label: "Git commit identity", value: idVal},
	}
}

func (m *accountModal) Update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case accountLoadedMsg:
		if msg.gen != m.loadGen {
			return nil
		}
		m.loading = ""
		m.loaded = true
		if msg.err != nil {
			m.loadErr = msg.err.Error()
		} else {
			m.github, m.identity = msg.github, msg.identity
		}
		return nil
	case openURLMsg:
		if m.busyGen == 0 || msg.reqGen != m.busyGen {
			return nil
		}
		m.busy = ""
		return nil
	case tea.KeyPressMsg:
		ks := msg.String()
		if ks == "esc" {
			a.popModal()
			return nil
		}
		if m.busy != "" {
			return nil
		}
		rows := m.rows(a)
		if m.nav.key(ks, len(rows)) {
			return nil
		}
		if ks != "enter" {
			return nil
		}
		m.nav.clamp(len(rows))
		switch m.nav.sel {
		case 0:
			prevTheme := activeTheme
			i := slices.Index(Themes, a.prefs.Theme)
			next := Themes[(i+1)%len(Themes)]
			a.updatePrefs(func(p *prefs.Prefs) { p.Theme = next })
			applyTheme(resolveTheme(a.prefs.Theme, a.terminalLight))
			if activeTheme != prevTheme && a.conv != nil && a.conv.initialized {
				return a.resetScrollback()
			}
		case 1:
			a.updatePrefs(func(p *prefs.Prefs) { p.Newline = !p.Newline })
		case 2:
			return a.cycleWork()
		case 3:
			m.busy = "Starting GitHub sign-in…"
			m.busyGen = a.nextReqGen()
			gen := m.busyGen
			return call(func(ctx context.Context) (*wire.GitHubLink, error) {
				return a.api.GitHubSignIn(ctx)
			}, func(l *wire.GitHubLink, err error) tea.Msg {
				url := ""
				if l != nil {
					url = l.URL
				}
				return openURLMsg{reqGen: gen, url: url, say: "Opened GitHub sign-in: " + url, err: err}
			})
		case 4:
			a.flash("Edit with: barad git identity --name … --email …", false)
		}
	}
	return nil
}

func (m *accountModal) View(a *app, w, h int) []string {
	email := a.api.Email()
	if email == "" {
		email = "(signed in)"
	}
	line := Line{S("  Signed in as ", SMuted), S(email, SText.Bold(true)), S("  ·  barad "+a.opts.Version, SFaint)}
	if a.updateVersion != "" {
		line = append(line, S("  ("+a.updateVersion+" available — run `barad update`)", SWarn))
	}
	status := m.busy
	if status == "" {
		status = m.loading
	}
	return renderModal(a, "Account & Preferences", []Line{line}, status, m.rows(a), &m.nav, nil,
		"Enter toggle/open · Esc close", w, h)
}
