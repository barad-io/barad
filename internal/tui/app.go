// Package tui implements Barad's primary-buffer inline coding-agent TUI:
// full-width conversation viewport backed by native terminal scrollback,
// pinned bottom composer with slash commands and @file completion, single-line
// status footer, on-demand overlays with 100% web-app parity, and per-pane
// OSC 7501 status reporting for Rex and modern terminal multiplexers.
package tui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/api"
	"github.com/barad-io/barad/internal/prefs"
	"github.com/barad-io/barad/internal/sessionutil"
	"github.com/barad-io/barad/internal/shell"
	"github.com/barad-io/barad/internal/update"
	"github.com/barad-io/barad/wire"
)

// Options controls how the Barad TUI launches.
type Options struct {
	SessionQuery  string // attach directly to a matching session ID or name
	Resume        bool   // attach directly to the last active session
	SingleSession bool   // lock TUI to one session (for embedded tabs like Rex)
	Version       string // build version string
}

type app struct {
	api           *api.Client
	opts          Options
	w, h          int
	frame         int
	now           time.Time
	prefs         prefs.Prefs
	terminalLight *bool
	exit          error
	quitting      bool

	// Account caches.
	sessions      []wire.Session
	archived      []wire.Session
	listed        bool
	listing       bool
	relist        bool
	projects      remote[[]wire.Project]
	agents        remote[[]wire.AgentSpec]
	repos         remote[[]api.Repository]
	sessionRepos  map[string]*remote[[]wire.SessionGitRepository]
	envs          map[string]*remote[*wire.EnvironmentView]
	wsFiles       map[string][]string
	wsFetchedDirs map[string]map[string]bool
	online        bool
	status        statusTracker
	resume        resumeTracker
	chrome        rexChrome
	herdr         *herdrReporter

	// Active session + primary-buffer scrollback state.
	conv              *conversation
	sb                scrollbackState
	resizeGen         uint64
	lastActiveTurnID  string
	cancelRequestedOn string

	// Adaptive tick & fallback poll tracking (zero idle churn, zero stale UI).
	tickGen      uint64
	tickInterval time.Duration
	lastSyncPoll time.Time
	lastListPoll time.Time

	// Composer & modal stack (picker, panels, transcript pager).
	comp        Editor
	attach      []attachment
	drafts      map[string]sessionDraft
	sentHistory map[string][]string
	histIdx     int
	histDraft   string
	compSel     int
	modals      []overlay
	modalReqGen uint64

	toast         string
	toastBad      bool
	toastAt       time.Time
	updateVersion string

	tunnels map[string]*activeTunnel
}

type sessionDraft struct {
	text   string
	pos    int
	attach []attachment
}

// Run launches the primary-buffer inline Barad TUI for a signed-in client.
func Run(client *api.Client, opts Options) error {
	a := newApp(client, opts)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() {
		a.closeAllTunnels()
		a.herdr.close()
		closeCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		client.CloseAllFiles(closeCtx)
	}()
	p := tea.NewProgram(a, tea.WithFPS(60))
	go a.follow(ctx, p)
	if _, err := p.Run(); err != nil {
		return err
	}
	return a.exit
}

func newApp(client *api.Client, opts Options) *app {
	a := &app{
		api:           client,
		opts:          opts,
		w:             100,
		h:             30,
		now:           time.Now(),
		prefs:         prefs.Load(),
		sessionRepos:  map[string]*remote[[]wire.SessionGitRepository]{},
		envs:          map[string]*remote[*wire.EnvironmentView]{},
		wsFiles:       map[string][]string{},
		wsFetchedDirs: map[string]map[string]bool{},
		resume:        resumeTracker{singleSession: opts.SingleSession},
		chrome:        newRexChrome(opts.SingleSession),
		herdr:         newHerdrReporter(opts.SingleSession),
		sb:            newScrollbackState(),
		drafts:        map[string]sessionDraft{},
		sentHistory:   map[string][]string{},
		histIdx:       -1,
	}
	for sid, text := range a.prefs.Drafts {
		if strings.TrimSpace(text) != "" {
			a.drafts[sid] = sessionDraft{text: text, pos: len([]rune(text))}
		}
	}
	applyTheme(resolveTheme(a.prefs.Theme, nil))
	if opts.SessionQuery == "" && !opts.Resume && !opts.SingleSession {
		a.openModal(&pickerOverlay{})
	}
	return a
}

func (a *app) topModal() overlay {
	if len(a.modals) == 0 {
		return nil
	}
	return a.modals[len(a.modals)-1]
}

func (a *app) openModal(m overlay) {
	a.modals = []overlay{m}
}

func (a *app) pushModal(m overlay) {
	a.modals = append(a.modals, m)
}

func (a *app) nextReqGen() uint64 {
	a.modalReqGen++
	return a.modalReqGen
}

func (a *app) ensureModalOrSession() {
	if len(a.modals) == 0 && a.conv == nil && !a.quitting && !a.opts.SingleSession {
		a.modals = []overlay{&pickerOverlay{}}
	}
}

func (a *app) popModal() {
	if len(a.modals) > 0 {
		a.modals = a.modals[:len(a.modals)-1]
	}
	a.ensureModalOrSession()
}

func (a *app) closeModals() {
	a.modals = nil
}

func (a *app) closeModal(target overlay) {
	for i := len(a.modals) - 1; i >= 0; i-- {
		if a.modals[i] == target {
			a.modals = slices.Delete(a.modals, i, i+1)
			break
		}
	}
	a.ensureModalOrSession()
}

func (a *app) inAltScreen() bool {
	return len(a.modals) > 0
}

func (a *app) follow(ctx context.Context, p *tea.Program) {
	hints := make(chan api.Dirty)
	go func() {
		for {
			select {
			case h := <-hints:
				p.Send(dirtyMsg(h))
			case <-ctx.Done():
				return
			}
		}
	}()
	wait := time.Second
	for ctx.Err() == nil {
		began := time.Now()
		err := a.api.Updates(ctx, func() { p.Send(onlineMsg{online: true}) }, hints)
		if ctx.Err() != nil {
			return
		}
		p.Send(onlineMsg{err: err})
		if errors.Is(err, api.ErrSignedOut) {
			return
		}
		if time.Since(began) > time.Minute {
			wait = time.Second
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		wait = min(wait*2, 30*time.Second)
	}
}

// ---------------------------------------------------------------- messages

type (
	tickMsg struct {
		at  time.Time
		gen uint64
	}
	resizeReflowMsg struct{ gen uint64 }
	onlineMsg       struct {
		online bool
		err    error
	}
	dirtyMsg    api.Dirty
	sessionsMsg struct {
		sessions []wire.Session
		err      error
	}
	syncMsg struct {
		id   string
		data *api.Sync
		err  error
	}
	olderMsg struct {
		id   string
		data *api.Older
		err  error
	}
	sentMsg struct {
		id, requestID, text string
		attach              []attachment
		err                 error
	}
	sessionCreatedMsg struct {
		reqGen  uint64
		session *wire.Session
		err     error
	}
	sessionMutatedMsg struct {
		reqGen  uint64
		say     string
		session *wire.Session
		err     error
		resync  bool
		relist  bool
	}
	sessionDeletedMsg struct {
		sessionID string
		err       error
	}
	projectMutatedMsg struct {
		reqGen    uint64
		say       string
		deletedID string
		err       error
	}
	repoMutatedMsg struct {
		reqGen    uint64
		sessionID string
		say       string
		err       error
	}
	openURLMsg struct {
		reqGen uint64
		url    string
		say    string
		err    error
	}
	sharePublishedMsg struct {
		reqGen uint64
		url    string
		err    error
	}
	cancelTurnDoneMsg struct {
		turnID    string
		sessionID string
		err       error
	}
	popPendingDoneMsg struct {
		sessionID string
		reqID     string
		text      string
		err       error
	}
	clipboardImageMsg struct {
		data []byte
		err  error
	}
	agentsMsg struct {
		res *wire.AgentsResponse
		err error
	}
	projectsMsg struct {
		projects []wire.Project
		err      error
	}
	reposMsg struct {
		repos []api.Repository
		err   error
	}
	sessionReposMsg struct {
		id    string
		repos []wire.SessionGitRepository
		err   error
	}
	envLoadedMsg struct {
		reqGen uint64
		key    string
		view   *wire.EnvironmentView
		err    error
		saved  bool
	}
	filesLoadedMsg struct {
		sessionID string
		dir       string
		entries   []wire.FileEntry
		err       error
		reqGen    uint64
	}
	execDoneMsg struct {
		kind string
		err  error
	}
	editorDoneMsg struct {
		path string
		err  error
	}
	updateCheckedMsg struct {
		latest string
		at     time.Time
		cached bool
	}
)

const (
	fastTickEvery    = 100 * time.Millisecond // active spinners, live turns, background tasks, toasts
	slowTickEvery    = 5 * time.Second        // other active sessions, pending queue, open picker ago(), offline
	idleTickEvery    = 60 * time.Second       // low-power safety heartbeat when completely idle on live WS
	syncPollInterval = 2500 * time.Millisecond
	listPollInterval = 12500 * time.Millisecond
)

func (a *app) needsFastTick() bool {
	if a.toast != "" || !a.listed {
		return true
	}
	if a.conv != nil {
		s := a.conv.session
		if !a.conv.initialized || a.conv.loadingOlder || a.conv.backfilling || a.sb.isClearing() ||
			s.CurrentTurnID != "" || s.HasBackgroundTasks() ||
			s.MachineStatus == wire.MachineStatusHydrating || len(a.conv.sending) > 0 {
			return true
		}
	}
	if m := a.topModal(); m != nil && m.Animating(a) {
		return true
	}
	return false
}

func (a *app) needsSlowTick() bool {
	if !a.online {
		return true
	}
	if a.conv != nil && (a.conv.session.PendingTurn || len(a.conv.pending) > 0) {
		return true
	}
	if _, isPicker := a.topModal().(*pickerOverlay); isPicker {
		return true
	}
	for _, s := range a.sessions {
		if (a.conv == nil || s.SessionID != a.conv.id) &&
			(s.CurrentTurnID != "" || s.HasBackgroundTasks() || s.MachineStatus == wire.MachineStatusHydrating) {
			return true
		}
	}
	return false
}

func (a *app) desiredTickInterval() time.Duration {
	switch {
	case a.needsFastTick():
		return fastTickEvery
	case a.needsSlowTick():
		return slowTickEvery
	default:
		return idleTickEvery
	}
}

func (a *app) scheduleTick(d time.Duration) tea.Cmd {
	a.tickGen++
	a.tickInterval = d
	gen := a.tickGen
	return tea.Tick(d, func(t time.Time) tea.Msg { return tickMsg{at: t, gen: gen} })
}

// ensureTick immediately upgrades a slow/idle timer whenever state transitions
// into an active phase so spinners, toasts, and live turns never lag.
func (a *app) ensureTick() tea.Cmd {
	if a.tickInterval == 0 {
		return nil
	}
	want := a.desiredTickInterval()
	if want < a.tickInterval {
		return a.scheduleTick(want)
	}
	return nil
}

func (a *app) updatePrefs(fn func(*prefs.Prefs)) {
	a.prefs, _ = prefs.Update(fn)
}

func call[T any](f func(ctx context.Context) (T, error), done func(T, error) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		v, err := f(ctx)
		return done(v, err)
	}
}

func (a *app) Init() tea.Cmd {
	return tea.Batch(
		a.scheduleTick(a.desiredTickInterval()),
		a.list(),
		a.loadAgents(),
		a.loadProjects(),
		a.checkUpdate(),
		tea.RequestBackgroundColor,
	)
}

func (a *app) checkUpdate() tea.Cmd {
	if !update.Released(a.opts.Version) {
		return nil
	}
	if !a.prefs.LatestCheckedAt.IsZero() && time.Since(a.prefs.LatestCheckedAt) < 24*time.Hour {
		if update.Newer(a.prefs.Latest, a.opts.Version) {
			latest := a.prefs.Latest
			return func() tea.Msg {
				return updateCheckedMsg{latest: latest, cached: true}
			}
		}
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		latest, err := update.Latest(ctx)
		if err != nil || latest == "" {
			return nil
		}
		return updateCheckedMsg{latest: latest, at: time.Now()}
	}
}

// syncHostChrome keeps all host-terminal reporters (OSC 7501 status, OSC 7577
// resume, Rex window chrome, and Herdr pane metadata) in sync from one choke
// point. Every reporter deduplicates unchanged emissions.
func (a *app) syncHostChrome() tea.Cmd {
	if a.quitting || a.conv == nil {
		return nil
	}
	ps := a.status.compute(a.conv)
	projName := ""
	pid := sessionutil.ProjectOf(a.conv.session)
	for _, p := range a.projects.data {
		if p.ProjectID == pid {
			projName = p.Name
			break
		}
	}
	a.herdr.sync(a.conv, projName, ps)
	var cmds []tea.Cmd
	if c := a.status.emitStatus(ps); c != nil {
		cmds = append(cmds, c)
	}
	if c := a.resume.emit(a.conv); c != nil {
		cmds = append(cmds, c)
	}
	if c := a.chrome.sync(a.conv); c != nil {
		cmds = append(cmds, c)
	}
	switch len(cmds) {
	case 0:
		return nil
	case 1:
		return cmds[0]
	default:
		return tea.Batch(cmds...)
	}
}

func (a *app) quit() tea.Cmd {
	a.quitting = true
	if a.conv != nil {
		sid := a.conv.id
		a.saveCurrentDraft()
		text := a.comp.Value()
		if strings.TrimSpace(text) != strings.TrimSpace(a.prefs.Drafts[sid]) || text != a.prefs.Drafts[sid] {
			a.updatePrefs(func(p *prefs.Prefs) {
				p.SetDraft(sid, text)
			})
		}
	}
	a.closeAllTunnels()
	return tea.Sequence(a.status.clear(), a.resume.clear(), tea.Quit)
}

func (a *app) detachSession(sid string) tea.Cmd {
	delete(a.drafts, sid)
	if a.prefs.Drafts[sid] != "" {
		a.updatePrefs(func(p *prefs.Prefs) {
			p.SetDraft(sid, "")
		})
	}
	if at := a.tunnels[sid]; at != nil {
		delete(a.tunnels, sid)
		at.sess.Close()
	}
	closeFiles := a.closeFilesCmd(sid)
	a.conv = nil
	a.comp.Reset()
	a.attach = nil
	a.compSel = 0
	a.closeModals()
	a.sb = newScrollbackState()
	if a.opts.SingleSession {
		return tea.Batch(closeFiles, a.quit())
	}
	a.openModal(&pickerOverlay{})
	a.herdr.clear()
	return tea.Batch(closeFiles, clearTerminalScrollback(), a.status.clear(), a.resume.clear())
}

// ---------------------------------------------------------------- Update

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	wasAlt := a.inAltScreen()
	a.sb.wasAlt = wasAlt
	m, cmd := a.update(msg)
	var extra []tea.Cmd
	if cmd != nil {
		extra = append(extra, cmd)
	}
	if wasAlt && !a.inAltScreen() {
		if exitCmd := a.sb.onAltExit(); exitCmd != nil {
			extra = append(extra, exitCmd)
		}
	}
	if chromeCmd := a.syncHostChrome(); chromeCmd != nil {
		extra = append(extra, chromeCmd)
	}
	if tickCmd := a.ensureTick(); tickCmd != nil {
		extra = append(extra, tickCmd)
	}
	switch len(extra) {
	case 0:
		return m, nil
	case 1:
		return m, extra[0]
	default:
		return m, tea.Batch(extra...)
	}
}

func (a *app) forwardModal(msg tea.Msg) tea.Cmd {
	if m := a.topModal(); m != nil {
		return m.Update(a, msg)
	}
	return nil
}

func (a *app) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			a.w = msg.Width
		}
		if msg.Height > 0 {
			a.h = msg.Height
		}
		if a.conv != nil && a.conv.initialized && a.sb.flushedWidth > 0 && a.transcriptWidth() != a.sb.flushedWidth {
			a.resizeGen++
			gen := a.resizeGen
			return a, tea.Tick(150*time.Millisecond, func(time.Time) tea.Msg {
				return resizeReflowMsg{gen: gen}
			})
		}
		return a, nil

	case resizeReflowMsg:
		if msg.gen != a.resizeGen || a.conv == nil || !a.conv.initialized {
			return a, nil
		}
		if a.sb.flushedWidth == 0 || a.transcriptWidth() == a.sb.flushedWidth {
			return a, nil
		}
		return a, a.sb.scheduleReset(a.inAltScreen())

	case tea.BackgroundColorMsg:
		prevTheme := activeTheme
		light := !msg.IsDark()
		a.terminalLight = &light
		applyTheme(resolveTheme(a.prefs.Theme, a.terminalLight))
		if activeTheme != prevTheme && a.conv != nil && a.conv.initialized {
			return a, a.sb.scheduleReset(a.inAltScreen())
		}
		return a, nil

	case tickMsg:
		if msg.gen != 0 && msg.gen != a.tickGen {
			return a, nil
		}
		a.now = msg.at
		if a.toast != "" && a.now.Sub(a.toastAt) >= 5*time.Second {
			a.toast = ""
		}
		if a.needsFastTick() {
			a.frame++
		}
		cmds := []tea.Cmd{a.scheduleTick(a.desiredTickInterval())}
		if a.conv != nil && !a.conv.syncing && (a.lastSyncPoll.IsZero() || a.now.Sub(a.lastSyncPoll) >= syncPollInterval) {
			s := a.conv.session
			if s.CurrentTurnID != "" || s.HasBackgroundTasks() || s.MachineStatus == wire.MachineStatusHydrating || s.PendingTurn || len(a.conv.pending) > 0 || len(a.conv.sending) > 0 {
				a.lastSyncPoll = a.now
				cmds = append(cmds, a.syncConv(a.conv))
			}
		}
		if !a.opts.SingleSession && a.listed && !a.listing && (a.lastListPoll.IsZero() || a.now.Sub(a.lastListPoll) >= listPollInterval) {
			for _, s := range a.sessions {
				if (a.conv == nil || s.SessionID != a.conv.id) && (s.CurrentTurnID != "" || s.HasBackgroundTasks() || s.MachineStatus == wire.MachineStatusHydrating) {
					a.lastListPoll = a.now
					cmds = append(cmds, a.list())
					break
				}
			}
		}
		return a, tea.Batch(cmds...)

	case sbSettleMsg:
		if a.sb.onSettle(msg.gen, a.inAltScreen()) {
			return a, a.reconcileScrollback()
		}
		return a, nil

	case updateCheckedMsg:
		if !msg.cached && msg.latest != "" {
			a.updatePrefs(func(p *prefs.Prefs) {
				p.Latest = msg.latest
				p.LatestCheckedAt = msg.at
			})
		}
		if update.Newer(msg.latest, a.opts.Version) {
			a.updateVersion = msg.latest
			a.flash(fmt.Sprintf("barad %s available — run `barad update`", msg.latest), false)
		}
		return a, nil

	case onlineMsg:
		wasOffline := !a.online
		a.online = msg.online
		if errors.Is(msg.err, api.ErrSignedOut) {
			a.exit = errors.New("signed out; run barad login")
			return a, a.quit()
		}
		if msg.online && wasOffline {
			cmds := []tea.Cmd{a.list()}
			if a.conv != nil {
				cmds = append(cmds, a.syncConv(a.conv))
			}
			return a, tea.Batch(cmds...)
		}
		return a, nil

	case dirtyMsg:
		var cmds []tea.Cmd
		if len(msg.Summaries) > 0 {
			cmds = append(cmds, a.list())
		}
		if a.conv != nil && slices.Contains(msg.Sessions, a.conv.id) {
			cmds = append(cmds, a.syncConv(a.conv))
		}
		return a, tea.Batch(cmds...)

	case sessionsMsg:
		a.listing = false
		var cmds []tea.Cmd
		if a.relist {
			a.relist = false
			cmds = append(cmds, a.list())
		}
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, tea.Batch(cmds...)
		}
		wasListed := a.listed
		var prevByID map[string]wire.Session
		if wasListed {
			prevByID = make(map[string]wire.Session, len(a.sessions))
			for _, ps := range a.sessions {
				prevByID[ps.SessionID] = ps
			}
		}
		a.listed = true
		a.sessions, a.archived = nil, nil
		for _, s := range msg.sessions {
			if a.conv != nil && s.SessionID == a.conv.id {
				s = wire.NewerSession(a.conv.session, s)
			}
			switch {
			case s.MachineStatus == wire.MachineStatusDeleting:
			case sessionutil.IsArchived(s):
				a.archived = append(a.archived, s)
			default:
				a.sessions = append(a.sessions, s)
			}
		}
		if a.prefs.Reviewed == nil {
			a.updatePrefs(func(p *prefs.Prefs) {
				if p.Reviewed == nil {
					p.Read(msg.sessions)
				}
			})
		}
		if wasListed && a.conv != nil && !a.opts.SingleSession {
			a.notifyBackgroundTransitions(prevByID)
		}
		if a.conv != nil {
			for _, s := range msg.sessions {
				if s.SessionID == a.conv.id {
					s = wire.NewerSession(a.conv.session, s)
					prevTurnID := a.conv.session.CurrentTurnID
					prevTermID := a.conv.session.LatestTerminalTurnID
					prevPending := a.conv.session.PendingTurn
					prevBg := a.conv.session.ActiveBackgroundTasks
					prevBgLabels := a.conv.session.BackgroundTasks
					prevSteer := a.conv.session.SupportsSteering
					if a.lastActiveTurnID != "" && s.CurrentTurnID == "" && s.LatestTerminalTurnID == a.lastActiveTurnID {
						a.lastActiveTurnID = ""
						if s.LatestTerminalTurnStatus == wire.TurnStatusCompleted {
							a.status.markTurnCompleted(s.LatestTerminalTurnID)
						}
					}
					a.conv.session = s
					if s.CurrentTurnID != prevTurnID || s.LatestTerminalTurnID != prevTermID || s.PendingTurn != prevPending || s.ActiveBackgroundTasks != prevBg || !slices.Equal(s.BackgroundTasks, prevBgLabels) || s.SupportsSteering != prevSteer {
						a.conv.changed()
						if s.CurrentTurnID != prevTurnID || s.LatestTerminalTurnID != prevTermID || s.PendingTurn != prevPending || s.ActiveBackgroundTasks != prevBg {
							cmds = append(cmds, a.syncConv(a.conv))
						}
					}
					break
				}
			}
		}
		if a.conv == nil && (a.opts.SessionQuery != "" || a.opts.Resume) {
			if target, ok := a.resolveStartupSession(); ok {
				a.opts.SessionQuery, a.opts.Resume = "", false
				cmds = append(cmds, a.attachSession(target))
			} else if a.opts.SingleSession {
				if a.opts.SessionQuery != "" {
					a.exit = fmt.Errorf("session %q not found", a.opts.SessionQuery)
				} else {
					a.exit = errors.New("no session available to resume")
				}
				return a, a.quit()
			} else {
				if a.opts.SessionQuery != "" {
					a.flash(fmt.Sprintf("No session matching %q — pick one below", a.opts.SessionQuery), true)
				}
				a.opts.SessionQuery, a.opts.Resume = "", false
				a.openModal(&pickerOverlay{})
			}
		}
		return a, tea.Batch(cmds...)

	case syncMsg:
		if a.conv == nil || a.conv.id != msg.id {
			return a, nil
		}
		a.conv.syncing = false
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		prevTurn := a.lastActiveTurnID
		more := a.conv.applySync(msg.data)
		if a.conv.session.CurrentTurnID != "" {
			a.lastActiveTurnID = a.conv.session.CurrentTurnID
		} else if prevTurn != "" && a.conv.session.LatestTerminalTurnID == prevTurn {
			a.lastActiveTurnID = ""
			if a.conv.session.LatestTerminalTurnStatus == wire.TurnStatusCompleted {
				a.status.markTurnCompleted(prevTurn)
			}
		}
		if a.conv.session.LatestTerminalTurnID != "" && a.prefs.Reviewed[a.conv.id] != a.conv.session.LatestTerminalTurnID {
			s := a.conv.session
			a.updatePrefs(func(p *prefs.Prefs) { p.Read([]wire.Session{s}) })
		}
		var cmds []tea.Cmd
		for _, key := range a.conv.takePrunedKeys() {
			if a.sb.committed[key] {
				if resetCmd := a.sb.scheduleReset(a.inAltScreen()); resetCmd != nil {
					cmds = append(cmds, resetCmd)
				}
				break
			}
		}
		if !more && !a.sb.headerPrinted && !a.conv.backfilling {
			if bf := a.maybeAutoBackfill(); bf != nil {
				cmds = append(cmds, bf)
			}
		}
		if flushCmd := a.reconcileScrollback(); flushCmd != nil {
			cmds = append(cmds, flushCmd)
		}
		if more || a.conv.resync {
			a.conv.resync = false
			cmds = append(cmds, a.syncConv(a.conv))
		}
		if a.conv.session.MachineStatus == wire.MachineStatusHydrated {
			if !a.wsFetchedDirs[a.conv.id]["."] {
				if a.wsFetchedDirs[a.conv.id] == nil {
					a.wsFetchedDirs[a.conv.id] = map[string]bool{}
				}
				a.wsFetchedDirs[a.conv.id]["."] = true
				cmds = append(cmds, a.fetchFiles(a.conv.id, "."))
			}
		}
		return a, tea.Batch(cmds...)

	case olderMsg:
		if a.conv == nil || a.conv.id != msg.id {
			return a, nil
		}
		a.conv.loadingOlder = false
		wasBackfilling := a.conv.backfilling
		if msg.err != nil {
			a.conv.backfilling = false
			if wasBackfilling {
				return a, a.reconcileScrollback()
			}
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		pager, inPager := a.topModal().(*transcriptPager)
		var oldLines int
		if inPager {
			oldLines = len(pager.lines(a))
		}
		beforeKeys := make(map[string]bool, len(a.conv.blocks()))
		for _, b := range a.conv.blocks() {
			beforeKeys[b.key] = true
		}
		a.conv.applyOlder(msg.data)
		var newlyLoaded []scrollBlock
		for _, b := range a.conv.blocks() {
			if !beforeKeys[b.key] {
				newlyLoaded = append(newlyLoaded, b)
			}
		}
		if wasBackfilling {
			if len(newlyLoaded) > 0 {
				if bf := a.maybeAutoBackfill(); bf != nil {
					return a, bf
				}
			}
			a.conv.backfilling = false
			return a, a.reconcileScrollback()
		}
		if len(newlyLoaded) > 0 {
			a.flash("Loaded earlier history", false)
			if inPager {
				newLines := len(pager.lines(a))
				delta := max(0, newLines-oldLines)
				bodyH := pager.bodyHeight(a.h)
				pager.scroll = max(0, pager.scroll+delta-max(1, bodyH/2))
				a.sb.scheduleReset(true)
				return a, nil
			}
			return a, a.resetScrollback()
		}
		a.flash("No older messages", false)
		return a, nil

	case sentMsg:
		if msg.err != nil {
			if a.conv != nil && a.conv.id == msg.id {
				a.conv.sending = slices.DeleteFunc(a.conv.sending, func(p api.PendingMessage) bool { return p.RequestID == msg.requestID })
				a.conv.changed()
				if a.comp.Value() == "" {
					a.comp.Insert(msg.text)
				}
				a.attach = append(msg.attach, a.attach...)
			} else if msg.id != "" {
				d := a.drafts[msg.id]
				if strings.TrimSpace(d.text) == "" && strings.TrimSpace(msg.text) != "" {
					d.text = msg.text
					d.pos = len([]rune(msg.text))
				}
				if len(msg.attach) > 0 {
					d.attach = append(slices.Clone(msg.attach), d.attach...)
				}
				if strings.TrimSpace(d.text) != "" || len(d.attach) > 0 {
					a.drafts[msg.id] = d
					a.updatePrefs(func(p *prefs.Prefs) {
						p.SetDraft(msg.id, d.text)
					})
				}
			}
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		if a.conv != nil && a.conv.id == msg.id {
			return a, a.syncConv(a.conv)
		}
		return a, nil

	case sessionCreatedMsg:
		if msg.err != nil {
			if _, ok := a.topModal().(*newSessionModal); ok {
				return a, a.forwardModal(msg)
			}
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		a.closeModals()
		a.sessions = append([]wire.Session{*msg.session}, a.sessions...)
		a.flash("Created "+sessionTitle(*msg.session), false)
		return a, tea.Batch(a.list(), a.attachSession(*msg.session))

	case sessionMutatedMsg:
		modalCmd := a.forwardModal(msg)
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, modalCmd
		}
		if msg.say != "" {
			a.flash(msg.say, false)
		}
		var cmds []tea.Cmd
		if modalCmd != nil {
			cmds = append(cmds, modalCmd)
		}
		if msg.session != nil && a.conv != nil && a.conv.id == msg.session.SessionID {
			a.conv.session = *msg.session
		}
		if msg.relist {
			cmds = append(cmds, a.list())
		}
		if msg.resync && a.conv != nil {
			cmds = append(cmds, a.syncConv(a.conv))
		}
		return a, tea.Batch(cmds...)

	case sessionDeletedMsg:
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		a.flash("Deleting session…", false)
		var cmds []tea.Cmd
		if a.conv != nil && a.conv.id == msg.sessionID {
			cmds = append(cmds, a.detachSession(msg.sessionID))
		}
		cmds = append(cmds, a.list())
		return a, tea.Batch(cmds...)

	case projectMutatedMsg:
		modalCmd := a.forwardModal(msg)
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, modalCmd
		}
		if msg.say != "" {
			a.flash(msg.say, false)
		}
		return a, tea.Batch(modalCmd, a.loadProjects())

	case repoMutatedMsg:
		modalCmd := a.forwardModal(msg)
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, modalCmd
		}
		if msg.say != "" {
			a.flash(msg.say, false)
		}
		return a, tea.Batch(modalCmd, a.loadSessionRepos(msg.sessionID))

	case openURLMsg:
		modalCmd := a.forwardModal(msg)
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, modalCmd
		}
		if msg.url != "" {
			a.openURLFlash(msg.url, msg.say)
		}
		return a, modalCmd

	case sharePublishedMsg:
		modalCmd := a.forwardModal(msg)
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, modalCmd
		}
		if pm, ok := a.topModal().(*publicationsModal); ok && (msg.reqGen == 0 || pm.reqGen == msg.reqGen) {
			a.closeModals()
		}
		a.flash("Share link printed above", false)
		line := Line{S("Published share link: ", SMuted), S(msg.url, linked(SAgent.Underline(true), msg.url))}.Paint(nil, 0)
		return a, tea.Batch(modalCmd, a.printScrollbackLines([]string{"", line}))

	case cancelTurnDoneMsg:
		if msg.err != nil {
			if a.cancelRequestedOn == msg.turnID {
				a.cancelRequestedOn = ""
			}
			a.flash(msg.err.Error(), true)
		}
		if a.conv != nil && a.conv.id == msg.sessionID {
			return a, a.syncConv(a.conv)
		}
		return a, nil

	case popPendingDoneMsg:
		if msg.err != nil {
			a.flash("Could not cancel queued prompt: "+msg.err.Error(), true)
			if a.conv != nil && a.conv.id == msg.sessionID {
				return a, a.syncConv(a.conv)
			}
			return a, nil
		}
		if a.conv != nil && a.conv.id == msg.sessionID {
			a.conv.pending = slices.DeleteFunc(a.conv.pending, func(p api.PendingMessage) bool {
				return p.RequestID == msg.reqID
			})
			a.conv.changed()
			if trimmed := strings.TrimSpace(msg.text); trimmed != "" {
				cur := a.comp.Value()
				if strings.TrimSpace(cur) == "" {
					a.comp.Set(trimmed)
				} else {
					a.comp.Set(trimmed + "\n" + cur)
				}
				a.resetHistory()
				a.saveCurrentDraft()
				a.flash("Pulled queued prompt back into composer", false)
			} else {
				a.flash("Cancelled queued prompt", false)
			}
			return a, a.syncConv(a.conv)
		}
		return a, nil

	case clipboardImageMsg:
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		at := attachment{
			Name:      fmt.Sprintf("clipboard-%s.png", time.Now().Format("150405")),
			Data:      msg.data,
			MediaType: "image/png",
		}
		if err := sessionutil.ValidateAttachments(append(slices.Clone(a.attach), at)); err != nil {
			a.flash(err.Error(), true)
			return a, nil
		}
		a.attach = append(a.attach, at)
		a.flash("Attached clipboard image", false)
		return a, nil

	case agentsMsg:
		var list []wire.AgentSpec
		if msg.res != nil {
			list = msg.res.Agents
		}
		a.agents.finish(list, msg.err)
		if msg.err != nil {
			a.flash("Could not load harnesses: "+msg.err.Error(), true)
		}
		return a, nil

	case projectsMsg:
		a.projects.finish(msg.projects, msg.err)
		return a, nil

	case reposMsg:
		a.repos.finish(msg.repos, msg.err)
		return a, nil

	case sessionReposMsg:
		remoteGet(a.sessionRepos, msg.id).finish(msg.repos, msg.err)
		if msg.err != nil {
			a.flash("Could not load session repositories: "+msg.err.Error(), true)
		}
		return a, nil

	case envLoadedMsg:
		remoteGet(a.envs, msg.key).finish(msg.view, msg.err)
		modalCmd := a.forwardModal(msg)
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, modalCmd
		}
		if msg.saved {
			a.flash("Environment updated", false)
		}
		return a, modalCmd

	case filesLoadedMsg:
		var cmds []tea.Cmd
		if msg.err == nil {
			var subdirs []string
			if !strings.HasPrefix(msg.dir, "/") {
				subdirs = a.mergeWorkspaceEntries(msg.sessionID, msg.dir, msg.entries)
			} else if msg.dir == "/workspace" {
				subdirs = a.mergeWorkspaceEntries(msg.sessionID, ".", msg.entries)
			} else if strings.HasPrefix(msg.dir, "/workspace/") {
				subdirs = a.mergeWorkspaceEntries(msg.sessionID, strings.TrimPrefix(msg.dir, "/workspace/"), msg.entries)
			}
			if msg.dir == "." && msg.reqGen == 0 && len(subdirs) > 0 {
				for _, sd := range subdirs {
					if !a.wsFetchedDirs[msg.sessionID][sd] {
						a.wsFetchedDirs[msg.sessionID][sd] = true
						cmds = append(cmds, a.fetchFiles(msg.sessionID, sd))
					}
				}
			}
		}
		if modalCmd := a.forwardModal(msg); modalCmd != nil {
			cmds = append(cmds, modalCmd)
		}
		return a, tea.Batch(cmds...)

	case tunnelOpenedMsg:
		return a, a.onTunnelOpened(msg)

	case tunnelClosedMsg:
		a.onTunnelClosed(msg)
		return a, nil

	case execDoneMsg:
		if msg.err != nil {
			a.flash(msg.kind+": "+msg.err.Error(), true)
		} else if msg.kind == "login" {
			a.flash("Harness sign-in finished — syncing session…", false)
		} else {
			a.flash("Returned from shell", false)
		}
		var cmds []tea.Cmd
		cmds = append(cmds, a.list())
		if a.conv != nil {
			if resetCmd := a.sb.scheduleReset(a.inAltScreen()); resetCmd != nil {
				cmds = append(cmds, resetCmd)
			}
			cmds = append(cmds, a.syncConv(a.conv))
		}
		return a, tea.Batch(cmds...)

	case editorDoneMsg:
		a.applyEditorResult(msg)
		var cmds []tea.Cmd
		if a.conv != nil {
			if resetCmd := a.sb.scheduleReset(a.inAltScreen()); resetCmd != nil {
				cmds = append(cmds, resetCmd)
			}
		}
		if dirCmd := a.maybeFetchAtDir(); dirCmd != nil {
			cmds = append(cmds, dirCmd)
		}
		return a, tea.Batch(cmds...)

	case tea.PasteMsg:
		if a.inAltScreen() {
			return a, a.forwardModal(msg)
		}
		pasted := strings.TrimSpace(msg.Content)
		if pasted != "" && !strings.Contains(pasted, "\n") {
			isFileURI := strings.HasPrefix(strings.Trim(pasted, `"'`), "file://")
			cleaned := sessionutil.CleanPastedPath(pasted)
			if isFileURI || (a.comp.Value() == "" && filepath.IsAbs(cleaned)) {
				if at, err := sessionutil.ReadAttachment(cleaned); err == nil && (isFileURI || sessionutil.IsImage(at.MediaType)) {
					if err := sessionutil.ValidateAttachments(append(slices.Clone(a.attach), at)); err != nil {
						a.flash(err.Error(), true)
						return a, nil
					}
					a.attach = append(a.attach, at)
					a.flash("Attached "+at.Name, false)
					return a, nil
				}
			}
		}
		a.comp.Insert(msg.Content)
		a.resetHistory()
		return a, a.maybeFetchAtDir()

	case tea.KeyPressMsg:
		a.status.ackUserInput()
		return a, a.handleKey(msg)

	default:
		return a, a.forwardModal(msg)
	}
}

func (a *app) handleKey(k tea.KeyPressMsg) tea.Cmd {
	ks := k.String()
	// Global Ctrl+P opens fuzzy session picker (disabled in single-session mode).
	if ks == "ctrl+p" {
		if a.opts.SingleSession {
			return nil
		}
		if _, isPicker := a.topModal().(*pickerOverlay); isPicker {
			if a.conv != nil {
				a.closeModals()
			}
			return nil
		}
		return a.openPicker("")
	}
	// Global Ctrl+D quits barad cleanly.
	if ks == "ctrl+d" {
		return a.quit()
	}
	// Global Ctrl+C cancels/clears without quitting (use Ctrl+D or /quit to exit).
	if ks == "ctrl+c" {
		if a.inAltScreen() {
			if a.conv == nil {
				a.flash("Press Ctrl+D or Esc to quit", false)
				return nil
			}
			a.closeModals()
			return nil
		}
		if a.conv != nil && a.conv.session.CurrentTurnID != "" && a.comp.Value() == "" {
			return a.cancelTurn()
		}
		if a.comp.Value() != "" {
			a.comp.Reset()
			a.resetHistory()
			a.flash("Cleared input", false)
			return nil
		}
		a.flash("Press Ctrl+D or /quit to exit", false)
		return nil
	}

	if m := a.topModal(); m != nil {
		return m.Update(a, k)
	}

	// Completion popup navigation (/commands or @files).
	if comps := a.completions(); len(comps) > 0 {
		switch ks {
		case "up":
			if a.compSel > 0 {
				a.compSel--
			} else {
				a.compSel = len(comps) - 1
			}
			return nil
		case "down":
			a.compSel = (a.compSel + 1) % len(comps)
			return nil
		case "tab":
			idx := min(max(0, a.compSel), len(comps)-1)
			return comps[idx].apply(a)
		case "enter":
			if !a.prefs.Newline {
				idx := min(max(0, a.compSel), len(comps)-1)
				return comps[idx].apply(a)
			}
		case "esc":
			a.comp.Reset()
			a.compSel = 0
			return nil
		}
	}

	switch ks {
	case "pgup":
		if a.conv != nil {
			return a.openTranscriptPager()
		}
		return nil
	case "pgdown", "pgdn":
		return nil
	case "esc":
		if a.conv != nil && a.conv.session.CurrentTurnID != "" {
			return a.cancelTurn()
		}
		return nil
	case "ctrl+t":
		return a.cycleWork()
	case "ctrl+g":
		return a.execExternalEditor()
	case "alt+up":
		if a.conv != nil && len(a.conv.pending) > 0 {
			return a.popQueuedPrompt("")
		}
		return nil
	case "up":
		if a.historyPrev(max(12, a.w-2)) {
			a.compSel = 0
			return nil
		}
	case "down":
		if a.historyNext(max(12, a.w-2)) {
			a.compSel = 0
			return nil
		}
	case "ctrl+v":
		return func() tea.Msg {
			data, err := clipboardImage()
			return clipboardImageMsg{data: data, err: err}
		}
	case "backspace":
		if a.comp.Value() == "" && len(a.attach) > 0 {
			a.attach = a.attach[:len(a.attach)-1]
			return nil
		}
	case "enter", "alt+enter", "ctrl+enter":
		sends := (ks == "enter") != a.prefs.Newline
		if !sends {
			a.comp.Insert("\n")
			a.resetHistory()
			return nil
		}
		val := strings.TrimSpace(a.comp.Value())
		if strings.HasPrefix(val, "/") {
			if cmd, ok := a.runSlash(val); ok {
				return cmd
			}
		}
		if a.conv == nil {
			if a.opts.SingleSession {
				return nil
			}
			return a.openPicker("")
		}
		if sessionutil.IsArchived(a.conv.session) {
			return nil
		}
		if !a.conv.session.IsV2() {
			a.flash("Legacy read-only session — run /continue to continue in v2", true)
			return nil
		}
		if val != "" || len(a.attach) > 0 {
			return a.sendMessage()
		}
		return nil
	}
	before := a.comp.Value()
	a.comp.Key(k, max(12, a.w-2))
	a.compSel = 0
	if a.comp.Value() != before {
		a.resetHistory()
		return a.maybeFetchAtDir()
	}
	return nil
}

// ---------------------------------------------------------------- View (Primary Buffer Inline)

func (a *app) View() tea.View {
	w := max(a.w, 32)
	if m := a.topModal(); m != nil {
		v := tea.NewView(strings.Join(m.View(a, w, max(a.h, 10)), "\n"))
		v.AltScreen = true
		v.MouseMode = tea.MouseModeNone
		v.WindowTitle = a.windowTitle()
		return v
	}
	if a.sb.phase == sbShrinking {
		a.sb.recordView(1)
		v := tea.NewView(a.renderFooter(w).Paint(nil, 0))
		v.AltScreen = false
		v.MouseMode = tea.MouseModeNone
		v.WindowTitle = a.windowTitle()
		return v
	}
	if a.conv != nil && (!a.conv.initialized || a.conv.backfilling || a.sb.isClearing()) {
		a.sb.recordView(1)
		line := a.renderFooter(w).Paint(nil, 0)
		if !a.conv.initialized || a.conv.backfilling {
			line = Line{S("  "+Spinner[a.frame%len(Spinner)]+" Loading conversation…", SMuted)}.Paint(nil, 0)
		}
		v := tea.NewView(line)
		v.AltScreen = false
		v.MouseMode = tea.MouseModeNone
		v.WindowTitle = a.windowTitle()
		return v
	}
	var sections []string

	// 1. Live active/unflushed exchange (streaming text, active tools, spinner).
	if a.conv != nil {
		if a.conv.loadingOlder {
			sections = append(sections, "", Line{S("  "+Spinner[a.frame%len(Spinner)]+" Loading earlier history…", SMuted)}.Paint(nil, 0))
		}
		blocks := a.conv.blocks()
		hasPrinted := a.sb.headerPrinted || len(a.sb.committed) > 0
		tw := a.transcriptWidth()
		for _, b := range blocks {
			if a.sb.committed[b.key] {
				continue
			}
			if hasPrinted || len(sections) > 0 {
				sections = append(sections, "")
			}
			rendered := renderExchange(a.conv, b.ex, tw, a.prefs.Work, a.frame, a.now, a.cancelRequestedOn)
			sections = append(sections, rendered...)
		}
		if a.conv.session.AuthRequired() {
			sections = append(sections, "", Line{
				S("⚠ ", SWarn.Bold(true)),
				S("Sign-in required for "+harnessLabel(a.conv.session.HarnessID())+" — run ", SWarn),
				S("/login", SAccent.Bold(true)),
				S(" to authenticate and run queued prompts", SWarn),
			}.Paint(nil, 0))
		} else if !a.conv.session.IsV2() {
			sections = append(sections, "", Line{
				S("ℹ ", SAgent),
				S("Legacy read-only session — run ", SMuted),
				S("/continue", SAccent.Bold(true)),
				S(" to continue in a new v2 session", SMuted),
			}.Paint(nil, 0))
		}
	}

	// 2. Background task activity + pending steering/queued prompts.
	for _, bl := range a.renderBackgroundBanner(w) {
		sections = append(sections, bl.Paint(nil, 0))
	}
	for _, ql := range a.renderQueuedBanner(w) {
		sections = append(sections, ql.Paint(nil, 0))
	}

	// Build bottom chrome (spacer/completion + composer + empty line + status bar).
	var bottom []string
	if compLine, ok := a.renderCompletionStrip(w); ok {
		bottom = append(bottom, compLine.Paint(nil, 0))
	} else if a.conv != nil && (len(sections) == 0 || sections[len(sections)-1] != "") {
		bottom = append(bottom, "")
	}
	for _, cl := range a.renderComposer(w) {
		bottom = append(bottom, cl.Paint(nil, 0))
	}
	bottom = append(bottom, "", a.renderFooter(w).Paint(nil, 0))

	sections = append(sections, bottom...)
	a.sb.recordView(len(sections))

	v := tea.NewView(strings.Join(sections, "\n"))
	v.AltScreen = false
	v.MouseMode = tea.MouseModeNone
	v.WindowTitle = a.windowTitle()
	return v
}

func (a *app) windowTitle() string {
	if a.conv == nil {
		return "barad"
	}
	return sessionutil.SanitizeLabel(sessionTitle(a.conv.session), "barad", 128) + " · barad"
}

func singleLinePaste(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func (a *app) resetScrollback() tea.Cmd {
	return a.sb.scheduleReset(a.inAltScreen())
}

func (a *app) printScrollbackLines(lines []string) tea.Cmd {
	a.sb.queueAdHoc(lines)
	return a.reconcileScrollback()
}

// ---------------------------------------------------------------- primary-buffer flushing

func (a *app) transcriptWidth() int {
	return max(a.w-2, 28)
}

const maxAutoBackfillPages = 6

func (a *app) maybeAutoBackfill() tea.Cmd {
	if a.conv == nil || !a.conv.initialized || !a.conv.hasOlder || a.conv.loadingOlder || a.conv.backfillPages >= maxAutoBackfillPages {
		return nil
	}
	target := max(a.h*3, 120)
	w := a.transcriptWidth()
	total := 0
	for _, b := range a.conv.blocks() {
		if b.moving {
			break
		}
		total += 1 + len(renderExchange(a.conv, b.ex, w, a.prefs.Work, a.frame, a.now, a.cancelRequestedOn))
		if total >= target {
			return nil
		}
	}
	a.conv.backfilling = true
	a.conv.backfillPages++
	return a.loadOlder()
}

func (a *app) renderSessionHeader(w int) []string {
	s := a.conv.session
	mark, mc := harnessMark(s.HarnessID())
	suffix := " · " + harnessLabel(s.HarnessID()) + "/" + a.displayModel(s)
	chromeW := ansi.StringWidth("── " + mark + " " + suffix + " ──")
	title := ansi.Truncate(sessionTitle(s), max(8, w-chromeW), "…")
	head := Line{
		S("── ", Fg(BorderDefault)),
		S(mark+" ", Fg(mc)),
		S(title, SText.Bold(true)),
		S(suffix, SMuted),
		S(" ──", Fg(BorderDefault)),
	}
	lines := []string{"", head.Paint(nil, 0)}
	if a.conv.hasOlder {
		lines = append(lines, Line{S(ansi.Truncate("  (earlier history available — press PgUp to scroll back or /tools → o)", w, "…"), SFaint)}.Paint(nil, 0))
	}
	return lines
}

// reconcileScrollback is the single primary-buffer flush path. It emits any
// pending alt-screen clear, then collects uncommitted immutable blocks and any
// ad-hoc lines. When the inline View() is taller than 1 line, it shrinks first
// WITHOUT marking blocks committed; committed/headerPrinted flip only on the
// actual write so terminal scrollback and state can never diverge.
func (a *app) reconcileScrollback() tea.Cmd {
	if a.inAltScreen() || a.sb.wasAlt || a.sb.phase != sbReady {
		return nil
	}
	if a.sb.clearAfterAlt {
		return a.sb.startClear()
	}
	var lines []string
	var toCommit []string
	printHeader := false
	w := a.transcriptWidth()
	if a.conv != nil && a.conv.initialized && !a.conv.backfilling {
		if !a.sb.headerPrinted {
			printHeader = true
			lines = append(lines, a.renderSessionHeader(w)...)
		}
		for _, b := range a.conv.blocks() {
			if a.sb.committed[b.key] {
				continue
			}
			if b.moving {
				break
			}
			lines = append(lines, "")
			lines = append(lines, renderExchange(a.conv, b.ex, w, a.prefs.Work, a.frame, a.now, a.cancelRequestedOn)...)
			toCommit = append(toCommit, b.key)
		}
	}
	if len(a.sb.adHoc) > 0 {
		lines = append(lines, a.sb.adHoc...)
	}
	if len(lines) == 0 {
		return nil
	}
	if a.sb.lastViewLines > 1 {
		return a.sb.startShrink()
	}
	if printHeader {
		a.sb.headerPrinted = true
	}
	for _, k := range toCommit {
		a.sb.committed[k] = true
	}
	if printHeader || len(toCommit) > 0 {
		a.sb.flushedWidth = w
	}
	a.sb.adHoc = nil
	return a.sb.emit(lines)
}

// ---------------------------------------------------------------- actions & API calls

func (a *app) saveCurrentDraft() {
	if a.conv == nil {
		return
	}
	sid := a.conv.id
	text := a.comp.Value()
	if strings.TrimSpace(text) == "" && len(a.attach) == 0 {
		delete(a.drafts, sid)
		return
	}
	a.drafts[sid] = sessionDraft{
		text:   text,
		pos:    a.comp.Pos,
		attach: slices.Clone(a.attach),
	}
}

func (a *app) loadDraft(sid string) {
	a.comp.Reset()
	a.resetHistory()
	a.attach = nil
	a.compSel = 0
	d, ok := a.drafts[sid]
	if !ok {
		return
	}
	if d.text != "" {
		a.comp.Insert(d.text)
		a.comp.Pos = min(max(0, d.pos), len(a.comp.Text))
	}
	a.attach = slices.Clone(d.attach)
}

func (a *app) hasDraft(sid string) bool {
	if sid == "" {
		return false
	}
	if a.conv != nil && a.conv.id == sid {
		return strings.TrimSpace(a.comp.Value()) != "" || len(a.attach) > 0
	}
	d, ok := a.drafts[sid]
	return ok && (strings.TrimSpace(d.text) != "" || len(d.attach) > 0)
}

func (a *app) attachSession(s wire.Session) tea.Cmd {
	if a.conv != nil && a.conv.id == s.SessionID {
		a.conv.session = s
		a.status.ackUserInput()
		a.updatePrefs(func(p *prefs.Prefs) {
			p.LastSession = s.SessionID
			p.Read([]wire.Session{s})
		})
		return a.syncConv(a.conv)
	}
	prevID := ""
	prevText := ""
	if a.conv != nil {
		prevID = a.conv.id
		prevText = a.comp.Value()
		a.saveCurrentDraft()
	}
	a.conv = newConversation(s)
	a.loadDraft(s.SessionID)
	a.resetHistory()
	a.lastActiveTurnID = s.CurrentTurnID
	a.cancelRequestedOn = ""
	a.status.ackUserInput()
	a.updatePrefs(func(p *prefs.Prefs) {
		p.LastSession = s.SessionID
		p.Read([]wire.Session{s})
		if prevID != "" {
			p.SetDraft(prevID, prevText)
		}
	})
	cmds := []tea.Cmd{a.syncConv(a.conv)}
	if prevID != "" {
		cmds = append(cmds, a.closeFilesCmd(prevID))
	}
	if prevID == "" && !a.sb.headerPrinted && !a.inAltScreen() && !a.sb.wasAlt {
		a.sb.needsClear = true
	} else if resetCmd := a.sb.scheduleReset(a.inAltScreen()); resetCmd != nil {
		cmds = append(cmds, resetCmd)
	}
	return tea.Batch(cmds...)
}

func (a *app) resolveStartupSession() (wire.Session, bool) {
	all := append(append([]wire.Session{}, a.sessions...), a.archived...)
	if a.opts.Resume {
		if id := a.prefs.LastSession; id != "" {
			for _, s := range all {
				if s.SessionID == id {
					return s, true
				}
			}
		}
		if len(a.sessions) > 0 {
			return a.sessions[0], true
		}
		return wire.Session{}, false
	}
	s, _, ok := sessionutil.MatchSession(all, a.opts.SessionQuery)
	return s, ok
}

func (a *app) sendMessage() tea.Cmd {
	c := a.conv
	text := strings.TrimSpace(a.comp.Value())
	atts := a.attach
	reqID := sessionutil.RandomID("msg_", 8)
	pending := api.PendingMessage{RequestID: reqID, Text: text, Kind: "sending", CreatedAt: a.now}
	for _, at := range atts {
		pending.Media = append(pending.Media, wire.PromptMediaRef{Filename: at.Name, MediaType: at.MediaType})
	}
	c.sending = append(c.sending, pending)
	c.changed()
	a.comp.Reset()
	a.resetHistory()
	a.recordSentPrompt(c.id, text)
	a.attach = nil
	a.compSel = 0
	id := c.id
	delete(a.drafts, id)
	if a.prefs.Drafts[id] != "" {
		a.updatePrefs(func(p *prefs.Prefs) {
			p.SetDraft(id, "")
		})
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		var ids []string
		for _, at := range atts {
			mid, err := a.api.UploadMedia(ctx, id, reqID, sessionutil.RandomID("media_", 10), at.Name, at.MediaType, at.Data)
			if err != nil {
				return sentMsg{id, reqID, text, atts, err}
			}
			ids = append(ids, mid)
		}
		_, err := a.api.SendMessage(ctx, id, reqID, text, ids)
		return sentMsg{id, reqID, text, atts, err}
	}
}

func (a *app) cancelTurn() tea.Cmd {
	c := a.conv
	if c == nil || c.session.CurrentTurnID == "" || a.cancelRequestedOn == c.session.CurrentTurnID {
		return nil
	}
	turnID := c.session.CurrentTurnID
	a.cancelRequestedOn = turnID
	a.flash("Stopping active turn…", false)
	id := c.id
	return call(func(ctx context.Context) (struct{}, error) {
		return struct{}{}, a.api.Cancel(ctx, id)
	}, func(_ struct{}, err error) tea.Msg {
		return cancelTurnDoneMsg{turnID: turnID, sessionID: id, err: err}
	})
}

func (a *app) execShell() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	s := a.conv.session
	if sessionutil.IsArchived(s) {
		a.flash("Archived session has no workspace VM", true)
		return nil
	}
	cmd := &shell.Command{Client: a.api, Session: s}
	return tea.Exec(cmd, func(err error) tea.Msg { return execDoneMsg{kind: "shell", err: err} })
}

func (a *app) execLogin() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	s := a.conv.session
	if sessionutil.IsArchived(s) {
		a.flash("Archived session has no workspace VM", true)
		return nil
	}
	agentID := s.HarnessID()
	cmd := &shell.Command{
		Client:       a.api,
		Session:      s,
		AgentID:      agentID,
		LoginCommand: shell.ResolveLoginCommand(agentID, a.agents.data),
	}
	return tea.Exec(cmd, func(err error) tea.Msg { return execDoneMsg{kind: "login", err: err} })
}

func (a *app) continueCurrentSession() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first (/sessions)", true)
		return nil
	}
	s := a.conv.session
	return call(func(ctx context.Context) (*wire.Session, error) {
		res, err := a.api.ContinueSession(ctx, s.SessionID, api.ContinueSessionRequest{})
		if err != nil {
			return nil, err
		}
		return &res.Session, nil
	}, func(ns *wire.Session, err error) tea.Msg {
		return sessionCreatedMsg{session: ns, err: err}
	})
}

func (a *app) openLatestMedia() tea.Cmd {
	if a.conv == nil {
		a.flash("Attach to a session first", true)
		return nil
	}
	pics := a.conv.pictures()
	if len(pics) == 0 {
		a.flash("No screenshots or attached images in this session", false)
		return nil
	}
	last := pics[len(pics)-1]
	id := a.conv.id
	return call(func(ctx context.Context) (string, error) {
		if last.mediaID != "" {
			return a.api.MediaURL(ctx, id, last.mediaID)
		}
		return a.api.ScreenshotURL(ctx, id, last.shot)
	}, func(u string, err error) tea.Msg {
		return openURLMsg{url: u, say: "Opened " + last.name, err: err}
	})
}

func (a *app) openURLFlash(u, okSay string) {
	if err := sessionutil.OpenURL(u); err != nil {
		a.flash(u, false)
		return
	}
	if okSay != "" {
		a.flash(okSay, false)
	} else {
		a.flash("Opened "+u, false)
	}
}

func (a *app) cycleWork() tea.Cmd {
	next := (a.prefs.Work + 1) % 3
	a.updatePrefs(func(p *prefs.Prefs) { p.Work = next })
	a.flash("Tool output: "+next.String(), false)
	if a.conv != nil && a.conv.initialized {
		return a.sb.scheduleReset(a.inAltScreen())
	}
	return nil
}

func (a *app) list() tea.Cmd {
	if a.listing {
		a.relist = true
		return nil
	}
	a.listing = true
	return call(a.api.Sessions, func(list []wire.Session, err error) tea.Msg { return sessionsMsg{list, err} })
}

func (a *app) syncConv(c *conversation) tea.Cmd {
	if c == nil {
		return nil
	}
	if c.syncing {
		c.resync = true
		return nil
	}
	c.syncing = true
	id, initial, afterT, afterE := c.id, !c.initialized, c.afterTranscript, c.afterEvent
	return call(func(ctx context.Context) (*api.Sync, error) {
		return a.api.Sync(ctx, id, initial, afterT, afterE)
	}, func(d *api.Sync, err error) tea.Msg { return syncMsg{id, d, err} })
}

func (a *app) loadOlder() tea.Cmd {
	c := a.conv
	if c == nil || !c.hasOlder || c.loadingOlder || c.before == 0 {
		return nil
	}
	c.loadingOlder = true
	id, before := c.id, c.before
	return call(func(ctx context.Context) (*api.Older, error) {
		return a.api.TranscriptBefore(ctx, id, before)
	}, func(d *api.Older, err error) tea.Msg { return olderMsg{id, d, err} })
}

func (a *app) loadAgents() tea.Cmd {
	if !a.agents.start() {
		return nil
	}
	return call(a.api.Agents, func(res *wire.AgentsResponse, err error) tea.Msg { return agentsMsg{res, err} })
}

func (a *app) loadProjects() tea.Cmd {
	if !a.projects.start() {
		return nil
	}
	return call(a.api.Projects, func(ps []wire.Project, err error) tea.Msg { return projectsMsg{ps, err} })
}

func (a *app) loadRepos() tea.Cmd {
	if !a.repos.start() {
		return nil
	}
	return call(a.api.Repositories, func(rs []api.Repository, err error) tea.Msg { return reposMsg{rs, err} })
}

func (a *app) loadSessionRepos(id string) tea.Cmd {
	if !remoteGet(a.sessionRepos, id).start() {
		return nil
	}
	return call(func(ctx context.Context) ([]wire.SessionGitRepository, error) {
		return a.api.SessionRepositories(ctx, id)
	}, func(rs []wire.SessionGitRepository, err error) tea.Msg { return sessionReposMsg{id, rs, err} })
}

func (a *app) loadEnv(owner api.EnvironmentOwner) tea.Cmd {
	key := owner.Kind + "/" + owner.ID
	if !remoteGet(a.envs, key).start() {
		return nil
	}
	return call(func(ctx context.Context) (*wire.EnvironmentView, error) {
		return a.api.Environment(ctx, owner)
	}, func(v *wire.EnvironmentView, err error) tea.Msg {
		return envLoadedMsg{key: key, view: v, err: err}
	})
}

func (a *app) notifyBackgroundTransitions(prevByID map[string]wire.Session) {
	if a.prefs.Silent {
		return
	}
	var authNames, failNames, doneNames []string
	for _, s := range a.sessions {
		if a.conv != nil && s.SessionID == a.conv.id {
			continue
		}
		prev, existed := prevByID[s.SessionID]
		if s.AuthRequired() && (!existed || !prev.AuthRequired()) {
			authNames = append(authNames, sessionTitle(s))
			continue
		}
		if s.LatestTerminalTurnID != "" && (!existed || s.LatestTerminalTurnID != prev.LatestTerminalTurnID) {
			switch s.LatestTerminalTurnStatus {
			case wire.TurnStatusFailed:
				failNames = append(failNames, sessionTitle(s))
			case wire.TurnStatusCompleted:
				doneNames = append(doneNames, sessionTitle(s))
			}
		}
	}
	switch {
	case len(authNames) == 1:
		a.flash("⚠ "+authNames[0]+" needs sign-in · Ctrl+P", true)
	case len(authNames) > 1:
		a.flash(fmt.Sprintf("⚠ %d sessions need sign-in · Ctrl+P", len(authNames)), true)
	case len(failNames) == 1:
		a.flash("✕ "+failNames[0]+" failed · Ctrl+P", true)
	case len(failNames) > 1:
		a.flash(fmt.Sprintf("✕ %d sessions failed · Ctrl+P", len(failNames)), true)
	case len(doneNames) == 1:
		a.flash("✓ "+doneNames[0]+" finished · Ctrl+P", false)
	case len(doneNames) > 1:
		a.flash(fmt.Sprintf("✓ %d sessions finished · Ctrl+P", len(doneNames)), false)
	}
}

func (a *app) closeFilesCmd(sessionID string) tea.Cmd {
	if sessionID == "" {
		return nil
	}
	apiClient := a.api
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		apiClient.CloseFiles(ctx, sessionID)
		return nil
	}
}

func (a *app) flash(msg string, bad bool) {
	a.now = time.Now()
	a.toast, a.toastBad, a.toastAt = singleLinePaste(msg), bad, a.now
}
