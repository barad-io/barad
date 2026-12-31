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

	// Account state.
	sessions            []wire.Session
	archived            []wire.Session
	listed              bool
	listing             bool
	relist              bool
	projects            []wire.Project
	projectsLoaded      bool
	projectsLoading     bool
	agents              []wire.AgentSpec
	agentsLoading       bool
	repos               []api.Repository
	reposLoaded         bool
	reposLoading        bool
	reposErr            string
	sessionRepos        map[string][]wire.SessionGitRepository
	sessionReposLoaded  map[string]bool
	sessionReposLoading map[string]bool
	envs                map[string]*wire.EnvironmentView
	envLoading          map[string]bool
	github              *wire.GitHubAccount
	identity            *wire.GitSettings
	usage               *wire.UsageReport
	workspace           *wire.WorkspaceUsage
	balance             *wire.BillingAccount
	history             []wire.BillingEntry
	usageDays           int
	usageTab            int
	wsFiles             map[string][]string
	wsFetchedDirs       map[string]map[string]bool
	online              bool
	status              statusTracker
	resume              resumeTracker
	chrome              rexChrome
	herdr               *herdrReporter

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

	// Composer & overlays.
	comp        Editor
	attach      []attachment
	drafts      map[string]sessionDraft
	sentHistory map[string][]string
	histIdx     int
	histDraft   string
	compSel     int
	ov          overlay
	transcript  *transcriptPager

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
		api:                 client,
		opts:                opts,
		w:                   100,
		h:                   30,
		now:                 time.Now(),
		prefs:               prefs.Load(),
		sessionRepos:        map[string][]wire.SessionGitRepository{},
		sessionReposLoaded:  map[string]bool{},
		sessionReposLoading: map[string]bool{},
		envs:                map[string]*wire.EnvironmentView{},
		envLoading:          map[string]bool{},
		wsFiles:             map[string][]string{},
		wsFetchedDirs:       map[string]map[string]bool{},
		resume:              resumeTracker{singleSession: opts.SingleSession},
		chrome:              newRexChrome(opts.SingleSession),
		herdr:               newHerdrReporter(opts.SingleSession),
		sb:                  newScrollbackState(),
		drafts:              map[string]sessionDraft{},
		sentHistory:         map[string][]string{},
		histIdx:             -1,
		usageDays:           30,
	}
	for sid, text := range a.prefs.Drafts {
		if strings.TrimSpace(text) != "" {
			a.drafts[sid] = sessionDraft{text: text, pos: len([]rune(text))}
		}
	}
	applyTheme(resolveTheme(a.prefs.Theme, nil))
	if opts.SessionQuery == "" && !opts.Resume && !opts.SingleSession {
		a.ov = &pickerOverlay{}
	}
	return a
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
	scrollbackClearedMsg struct {
		id  string
		gen uint64
	}
	flushPendingMsg struct{ gen uint64 }
	resizeReflowMsg struct{ gen uint64 }
	altExitedMsg    struct {
		gen             uint64
		sessionID       string
		clearScrollback bool
	}
	onlineMsg struct {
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
	createdMsg struct {
		session *wire.Session
		err     error
	}
	modelSavedMsg struct {
		session *wire.Session
		err     error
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
		key   string
		view  *wire.EnvironmentView
		err   error
		saved bool
	}
	filesLoadedMsg struct {
		sessionID   string
		dir         string
		entries     []wire.FileEntry
		err         error
		openOverlay bool
	}
	filePreviewMsg struct {
		sessionID string
		path      string
		content   string
		err       error
	}
	usageMsg struct {
		report    *wire.UsageReport
		workspace *wire.WorkspaceUsage
		balance   *wire.BillingAccount
		err       error
	}
	billingMsg struct {
		balance *wire.BillingAccount
		history []wire.BillingEntry
		err     error
	}
	accountInfoMsg struct {
		github   *wire.GitHubAccount
		identity *wire.GitSettings
		err      error
	}
	clipboardMsg struct {
		data []byte
		err  error
	}
	execDoneMsg struct {
		kind string
		err  error
	}
	editorDoneMsg struct {
		path string
		err  error
	}
	pendingCancelledMsg struct {
		sessionID string
		requestID string
		text      string
		err       error
	}
	shareMsg struct {
		url string
	}
	updateCheckedMsg struct {
		latest string
		at     time.Time
		cached bool
	}
	publicationsLoadedMsg struct {
		sessionID string
		pubs      []api.Publication
		err       error
	}
	doneMsg struct {
		say            string
		err            error
		relist         bool
		resync         bool
		session        *wire.Session
		detach         bool
		reloadProjects bool
		reloadBilling  bool
		reloadReposFor string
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
	switch ov := a.ov.(type) {
	case *listOverlay:
		if ov.loading != "" ||
			(ov.kind == ovAccount && (a.github == nil || a.identity == nil)) ||
			(ov.kind == ovUsage && a.usage == nil) ||
			(ov.kind == ovBilling && a.balance == nil) {
			return true
		}
	case *newSessionOverlay:
		if ov.busy || a.agentsLoading || a.projectsLoading || a.reposLoading {
			return true
		}
	case *modelOverlay:
		if a.agentsLoading {
			return true
		}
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
	if _, isPicker := a.ov.(*pickerOverlay); isPicker {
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

func (a *app) emitStatus() tea.Cmd {
	ps := a.status.compute(a.conv)
	projName := ""
	if a.conv != nil {
		pid := sessionutil.ProjectOf(a.conv.session)
		for _, p := range a.projects {
			if p.ProjectID == pid {
				projName = p.Name
				break
			}
		}
	}
	a.herdr.sync(a.conv, projName, ps)
	return a.status.emitStatus(ps)
}

func (a *app) quit() tea.Cmd {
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

// ---------------------------------------------------------------- Update

func (a *app) inAltScreen() bool {
	return a.ov != nil || a.transcript != nil
}

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	wasAlt := a.inAltScreen()
	a.sb.wasAlt = wasAlt
	m, cmd := a.update(msg)
	var extra []tea.Cmd
	if cmd != nil {
		extra = append(extra, cmd)
	}
	if wasAlt && !a.inAltScreen() {
		sid := ""
		if a.conv != nil {
			sid = a.conv.id
		}
		if exitCmd := a.sb.onAltExit(sid); exitCmd != nil {
			extra = append(extra, exitCmd)
		}
	}
	if tickCmd := a.ensureTick(); tickCmd != nil {
		extra = append(extra, tickCmd)
	}
	if len(extra) == 0 {
		return m, nil
	}
	if len(extra) == 1 {
		return m, extra[0]
	}
	return m, tea.Batch(extra...)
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
		return a, a.sb.scheduleReset(a.conv.id, a.inAltScreen())

	case tea.BackgroundColorMsg:
		prevTheme := activeTheme
		light := !msg.IsDark()
		a.terminalLight = &light
		applyTheme(resolveTheme(a.prefs.Theme, a.terminalLight))
		if activeTheme != prevTheme && a.conv != nil && a.conv.initialized {
			return a, a.sb.scheduleReset(a.conv.id, a.inAltScreen())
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
		// Wall-clock fallback sync/list poll while turn active, background tasks running, or waking.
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
		if c := a.emitStatus(); c != nil {
			cmds = append(cmds, c)
		}
		return a, tea.Batch(cmds...)

	case altExitedMsg:
		sid := ""
		if a.conv != nil {
			sid = a.conv.id
		}
		shouldFlush, cmd := a.sb.onAltExited(msg, sid)
		if shouldFlush {
			return a, a.flushCommitted()
		}
		return a, cmd

	case scrollbackClearedMsg:
		sid := ""
		if a.conv != nil {
			sid = a.conv.id
		}
		if a.sb.onCleared(msg, sid) {
			if cmd := a.flushCommitted(); cmd != nil {
				return a, cmd
			}
			if len(a.sb.pending) > 0 && !a.inAltScreen() {
				if a.sb.lastViewLines <= 1 {
					return a, a.sb.drain()
				}
				return a, a.sb.startShrink()
			}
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

	case flushPendingMsg:
		return a, a.sb.onFlushPending(msg, a.inAltScreen())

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
		// Notify when another (non-attached) session completes, fails, or hits Auth Gate.
		if wasListed && a.conv != nil && !a.opts.SingleSession {
			a.notifyBackgroundTransitions(prevByID)
		}
		// Keep attached session metadata fresh.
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
		// Handle initial auto-attach (`barad <session>` or `barad --resume`).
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
				a.ov = &pickerOverlay{}
			}
		}
		if c := a.emitStatus(); c != nil {
			cmds = append(cmds, c)
		}
		if c := a.chrome.sync(a.conv); c != nil {
			cmds = append(cmds, c)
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
		// Mark session read while attached.
		if a.conv.session.LatestTerminalTurnID != "" && a.prefs.Reviewed[a.conv.id] != a.conv.session.LatestTerminalTurnID {
			s := a.conv.session
			a.updatePrefs(func(p *prefs.Prefs) { p.Read([]wire.Session{s}) })
		}
		var cmds []tea.Cmd
		for _, key := range a.conv.takePrunedKeys() {
			if a.sb.committed[key] {
				if resetCmd := a.sb.scheduleReset(a.conv.id, a.inAltScreen()); resetCmd != nil {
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
		if flushCmd := a.flushCommitted(); flushCmd != nil {
			cmds = append(cmds, flushCmd)
		}
		if more || a.conv.resync {
			a.conv.resync = false
			cmds = append(cmds, a.syncConv(a.conv))
		}
		// Prefetch workspace root file list once when hydrated for `@` completion.
		if a.conv.session.MachineStatus == wire.MachineStatusHydrated {
			if !a.wsFetchedDirs[a.conv.id]["."] {
				if a.wsFetchedDirs[a.conv.id] == nil {
					a.wsFetchedDirs[a.conv.id] = map[string]bool{}
				}
				a.wsFetchedDirs[a.conv.id]["."] = true
				cmds = append(cmds, a.fetchFiles(a.conv.id, ".", false))
			}
		}
		if c := a.emitStatus(); c != nil {
			cmds = append(cmds, c)
		}
		if c := a.chrome.sync(a.conv); c != nil {
			cmds = append(cmds, c)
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
				return a, a.flushCommitted()
			}
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		var oldLines int
		if a.transcript != nil {
			oldLines = len(a.transcript.lines(a))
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
			return a, a.flushCommitted()
		}
		if len(newlyLoaded) > 0 {
			a.flash("Loaded earlier history", false)
			if a.transcript != nil {
				newLines := len(a.transcript.lines(a))
				delta := max(0, newLines-oldLines)
				bodyH := a.transcript.bodyHeight(a.h)
				a.transcript.scroll = max(0, a.transcript.scroll+delta-max(1, bodyH/2))
				// Schedule a clean primary-scrollback redraw on pager exit so
				// newly loaded earlier turns appear in native terminal scrollback.
				a.sb.scheduleReset(a.conv.id, true)
				return a, nil
			}
			return a, a.sb.scheduleReset(a.conv.id, false)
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
				// User switched sessions before the send failed: keep the failed
				// prompt in that session's draft so it is not lost.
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
			return a, tea.Batch(a.syncConv(a.conv), a.emitStatus())
		}
		return a, nil

	case createdMsg:
		if msg.err != nil {
			if n, ok := a.ov.(*newSessionOverlay); ok {
				n.busy = false
				n.errMsg = msg.err.Error()
			} else {
				a.flash(msg.err.Error(), true)
			}
			return a, nil
		}
		a.ov = nil
		a.sessions = append([]wire.Session{*msg.session}, a.sessions...)
		a.flash("Created "+sessionTitle(*msg.session), false)
		return a, tea.Batch(a.list(), a.attachSession(*msg.session))

	case modelSavedMsg:
		if msg.err != nil {
			if m, ok := a.ov.(*modelOverlay); ok {
				m.saving = false
				m.errMsg = msg.err.Error()
			} else {
				a.flash(msg.err.Error(), true)
			}
			return a, nil
		}
		if a.conv != nil && msg.session != nil && a.conv.id == msg.session.SessionID {
			a.conv.session = *msg.session
		}
		a.ov = nil
		a.flash("Updated model settings", false)
		return a, a.list()

	case agentsMsg:
		a.agentsLoading = false
		if msg.err == nil && msg.res != nil {
			a.agents = msg.res.Agents
			if n, ok := a.ov.(*newSessionOverlay); ok {
				n.applyProjectDefaults(a)
			}
		}
		return a, nil

	case projectsMsg:
		a.projectsLoading = false
		if msg.err == nil {
			a.projects = msg.projects
			a.projectsLoaded = true
			a.refreshListOverlay(ovProjects, func(*listOverlay) *listOverlay { return a.buildProjectsOverlay() })
			if a.conv != nil {
				a.refreshListOverlay(ovSettings, func(*listOverlay) *listOverlay { return a.buildSettingsOverlay(a.conv.session) })
				a.refreshListOverlay(ovMoveProject, func(*listOverlay) *listOverlay { return a.buildMoveProjectOverlay(a.conv.session) })
			}
			return a, a.emitStatus()
		}
		return a, nil

	case reposMsg:
		a.reposLoading = false
		if msg.err != nil {
			a.reposErr = msg.err.Error()
		} else {
			a.repos = msg.repos
			a.reposLoaded = true
			a.reposErr = ""
		}
		if a.conv != nil {
			a.refreshListOverlay(ovRepos, func(*listOverlay) *listOverlay { return a.buildReposOverlay(a.conv.session) })
		}
		return a, nil

	case sessionReposMsg:
		a.sessionReposLoading[msg.id] = false
		if msg.err == nil {
			a.sessionRepos[msg.id] = msg.repos
			a.sessionReposLoaded[msg.id] = true
			if a.conv != nil && a.conv.id == msg.id {
				a.refreshListOverlay(ovSettings, func(*listOverlay) *listOverlay { return a.buildSettingsOverlay(a.conv.session) })
				a.refreshListOverlay(ovRepos, func(*listOverlay) *listOverlay { return a.buildReposOverlay(a.conv.session) })
			}
		}
		return a, nil

	case envLoadedMsg:
		a.envLoading[msg.key] = false
		if msg.err != nil {
			if lo, ok := a.ov.(*listOverlay); ok {
				lo.loading = ""
			}
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		a.envs[msg.key] = msg.view
		if msg.saved {
			a.flash("Environment updated", false)
		}
		if a.conv != nil {
			a.refreshListOverlay(ovSettings, func(*listOverlay) *listOverlay { return a.buildSettingsOverlay(a.conv.session) })
		}
		a.refreshListOverlay(ovEnv, func(cur *listOverlay) *listOverlay {
			kind, id, _ := strings.Cut(msg.key, "/")
			return a.buildEnvOverlay(api.EnvironmentOwner{Kind: kind, ID: id}, cur.title)
		})
		return a, nil

	case filesLoadedMsg:
		matchesOverlay := false
		if msg.openOverlay && a.conv != nil && a.conv.id == msg.sessionID {
			if lo, ok := a.ov.(*listOverlay); ok && lo.kind == ovFiles && (lo.loadingDir == "" || lo.loadingDir == msg.dir) {
				matchesOverlay = true
			}
		}
		if msg.err != nil {
			if matchesOverlay {
				if lo, ok := a.ov.(*listOverlay); ok && len(lo.items) > 0 {
					lo.loading = ""
					lo.loadingDir = ""
				} else {
					a.ov = nil
				}
				a.flash(msg.err.Error(), true)
			}
			return a, nil
		}
		var subdirs []string
		if !strings.HasPrefix(msg.dir, "/") {
			subdirs = a.mergeWorkspaceEntries(msg.sessionID, msg.dir, msg.entries)
		} else if msg.dir == "/workspace" {
			subdirs = a.mergeWorkspaceEntries(msg.sessionID, ".", msg.entries)
		} else if strings.HasPrefix(msg.dir, "/workspace/") {
			subdirs = a.mergeWorkspaceEntries(msg.sessionID, strings.TrimPrefix(msg.dir, "/workspace/"), msg.entries)
		}
		var cmds []tea.Cmd
		if msg.dir == "." && !msg.openOverlay && len(subdirs) > 0 {
			for _, sd := range subdirs {
				if !a.wsFetchedDirs[msg.sessionID][sd] {
					a.wsFetchedDirs[msg.sessionID][sd] = true
					cmds = append(cmds, a.fetchFiles(msg.sessionID, sd, false))
				}
			}
		}
		if matchesOverlay {
			a.ov = a.buildFilesOverlay(msg.sessionID, msg.dir, msg.entries)
		}
		if len(cmds) > 0 {
			return a, tea.Batch(cmds...)
		}
		return a, nil

	case filePreviewMsg:
		lo, ok := a.ov.(*listOverlay)
		if !ok || lo.kind != ovFiles || a.conv == nil || (msg.sessionID != "" && a.conv.id != msg.sessionID) {
			return a, nil
		}
		lo.loading = ""
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		lo.viewer = &textViewer{
			title: "File · " + msg.path,
			lines: codeLines(msg.content, filepath.Ext(msg.path), max(30, a.w-4)),
		}
		return a, nil

	case usageMsg:
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		a.usage, a.workspace, a.balance = msg.report, msg.workspace, msg.balance
		return a, nil

	case billingMsg:
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		a.balance, a.history = msg.balance, msg.history
		a.refreshListOverlay(ovBilling, func(*listOverlay) *listOverlay { return a.buildBillingOverlay() })
		return a, nil

	case accountInfoMsg:
		if msg.err == nil {
			a.github, a.identity = msg.github, msg.identity
			a.refreshListOverlay(ovAccount, func(*listOverlay) *listOverlay { return a.buildAccountOverlay() })
		}
		return a, nil

	case clipboardMsg:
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
			// tea.Exec stops/closes the inline renderer (leaving the prior composer
			// in primary scrollback and resetting virtual y=0), so redraw cleanly.
			if resetCmd := a.sb.scheduleReset(a.conv.id, a.inAltScreen()); resetCmd != nil {
				cmds = append(cmds, resetCmd)
			}
			cmds = append(cmds, a.syncConv(a.conv))
		}
		return a, tea.Batch(cmds...)

	case editorDoneMsg:
		a.applyEditorResult(msg)
		var cmds []tea.Cmd
		if a.conv != nil {
			if resetCmd := a.sb.scheduleReset(a.conv.id, a.inAltScreen()); resetCmd != nil {
				cmds = append(cmds, resetCmd)
			}
		}
		if dirCmd := a.maybeFetchAtDir(); dirCmd != nil {
			cmds = append(cmds, dirCmd)
		}
		return a, tea.Batch(cmds...)

	case pendingCancelledMsg:
		return a, a.applyPendingCancelled(msg)

	case shareMsg:
		a.ov = nil
		a.flash("Share link printed above", false)
		line := Line{S("Published share link: ", SMuted), S(msg.url, linked(SAgent.Underline(true), msg.url))}.Paint(nil, 0)
		return a, a.sb.queuePrint([]string{"", line})

	case publicationsLoadedMsg:
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			if lo, ok := a.ov.(*listOverlay); ok {
				lo.loading = ""
			}
			return a, nil
		}
		a.refreshListOverlay(ovPublications, func(*listOverlay) *listOverlay { return a.buildPublicationsOverlay(msg.sessionID, msg.pubs) })
		return a, nil

	case doneMsg:
		if lo, ok := a.ov.(*listOverlay); ok {
			lo.loading = ""
		}
		if msg.err != nil {
			a.flash(msg.err.Error(), true)
			return a, nil
		}
		if msg.say != "" {
			a.flash(msg.say, false)
		}
		var cmds []tea.Cmd
		if msg.session != nil && a.conv != nil && a.conv.id == msg.session.SessionID {
			a.conv.session = *msg.session
			if c := a.chrome.sync(a.conv); c != nil {
				cmds = append(cmds, c)
			}
			a.refreshListOverlay(ovSettings, func(*listOverlay) *listOverlay { return a.buildSettingsOverlay(a.conv.session) })
		}
		if msg.detach {
			if a.conv != nil {
				sid := a.conv.id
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
				cmds = append(cmds, a.closeFilesCmd(sid))
			}
			a.conv = nil
			a.comp.Reset()
			a.attach = nil
			a.compSel = 0
			a.transcript = nil
			a.sb = newScrollbackState()
			if a.opts.SingleSession {
				return a, a.quit()
			}
			a.ov = &pickerOverlay{}
			a.herdr.clear()
			cmds = append(cmds, clearTerminalScrollback(), a.status.clear(), a.resume.clear())
		}
		if msg.relist {
			cmds = append(cmds, a.list())
		}
		if msg.resync && a.conv != nil {
			cmds = append(cmds, a.syncConv(a.conv))
		}
		if msg.reloadProjects {
			cmds = append(cmds, a.loadProjects())
		}
		if msg.reloadBilling {
			cmds = append(cmds, a.loadBilling())
		}
		if msg.reloadReposFor != "" {
			cmds = append(cmds, a.loadSessionRepos(msg.reloadReposFor))
		}
		return a, tea.Batch(cmds...)

	case tea.PasteMsg:
		if a.transcript != nil {
			return a, nil
		}
		if a.ov != nil {
			a.pasteIntoOverlay(msg.Content)
			return a, nil
		}
		pasted := strings.TrimSpace(msg.Content)
		if pasted != "" && !strings.Contains(pasted, "\n") {
			if at, err := readAttachment(pasted); err == nil {
				if err := sessionutil.ValidateAttachments(append(slices.Clone(a.attach), at)); err != nil {
					a.flash(err.Error(), true)
					return a, nil
				}
				a.attach = append(a.attach, at)
				a.flash("Attached "+at.Name, false)
				return a, nil
			}
		}
		a.comp.Insert(msg.Content)
		a.resetHistory()
		return a, a.maybeFetchAtDir()

	case tea.KeyPressMsg:
		a.status.ackUserInput()
		cmd := a.handleKey(msg)
		if stCmd := a.emitStatus(); stCmd != nil {
			return a, tea.Batch(cmd, stCmd)
		}
		return a, cmd
	}
	return a, nil
}

func (a *app) handleKey(k tea.KeyPressMsg) tea.Cmd {
	ks := k.String()
	// Global Ctrl+P opens fuzzy session picker (disabled in single-session mode).
	if ks == "ctrl+p" {
		if a.opts.SingleSession {
			return nil
		}
		if a.transcript != nil {
			flush := a.exitTranscriptPager()
			return tea.Batch(flush, a.openPicker(""))
		}
		if _, isPicker := a.ov.(*pickerOverlay); isPicker {
			if a.conv != nil {
				a.ov = nil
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
		if a.transcript != nil {
			return a.exitTranscriptPager()
		}
		if a.ov != nil {
			if a.conv == nil {
				a.flash("Press Ctrl+D or Esc to quit", false)
				return nil
			}
			a.ov = nil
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

	if a.transcript != nil {
		return a.transcript.Key(a, k)
	}

	if a.ov != nil {
		return a.ov.Key(a, k)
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
			return clipboardMsg{data, err}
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
	if a.transcript != nil && a.conv != nil {
		v := tea.NewView(a.transcript.View(a, w, max(a.h, 8)))
		v.AltScreen = true
		v.MouseMode = tea.MouseModeNone
		v.WindowTitle = a.windowTitle()
		return v
	}
	if a.ov != nil {
		h := max(a.h, 10)
		frame := renderOverlayFrame(a.ov, a, w, max(6, h-2))
		out := make([]string, 0, h)
		for _, ol := range frame {
			out = append(out, ol.Paint(nil, 0))
		}
		if len(out) > h-1 {
			out = out[:h-1]
		}
		for len(out) < h-1 {
			out = append(out, "")
		}
		out = append(out, a.renderFooter(w).Paint(nil, 0))
		v := tea.NewView(strings.Join(out, "\n"))
		v.AltScreen = true
		v.MouseMode = tea.MouseModeNone
		v.WindowTitle = a.windowTitle()
		return v
	}
	if a.sb.phase == sbShrinking {
		// Collapse the inline frame to the single-line status footer so Bubble Tea
		// keeps its relative cursor at y == 0 without flashing an empty void.
		a.sb.recordView(1, 1)
		v := tea.NewView(a.renderFooter(w).Paint(nil, 0))
		v.AltScreen = false
		v.MouseMode = tea.MouseModeNone
		v.WindowTitle = a.windowTitle()
		return v
	}
	if a.conv != nil && (!a.conv.initialized || a.conv.backfilling || a.sb.isClearing()) {
		// Single-line loading/clearing state keeps relative cursor at y == 0 so the
		// scrollback flush streams atomically in one DECSET 2026 frame with zero blink.
		a.sb.recordView(1, 1)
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
		// Render every block not yet committed to primary scrollback.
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
		// Auth Gate / legacy notices.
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
	liveLines := len(sections)

	// 2. Background task activity + pending steering/queued prompts.
	for _, bl := range a.renderBackgroundBanner(w) {
		sections = append(sections, bl.Paint(nil, 0))
	}
	for _, ql := range a.renderQueuedBanner(w) {
		sections = append(sections, ql.Paint(nil, 0))
	}

	// Build bottom chrome (spacer/completion + composer + empty line + status bar).
	var bottom []string
	// 3. Single-line completion strip (/commands or @files) occupies the exact
	// spacer row above the composer divider so opening/closing completions
	// never shifts the composer height or leaves blank rows below it.
	if compLine, ok := a.renderCompletionStrip(w); ok {
		bottom = append(bottom, compLine.Paint(nil, 0))
	} else if a.conv != nil && (len(sections) == 0 || sections[len(sections)-1] != "") {
		bottom = append(bottom, "")
	}

	// 4. Inline composer.
	for _, cl := range a.renderComposer(w) {
		bottom = append(bottom, cl.Paint(nil, 0))
	}

	// 5. Single empty line, then thin status footer.
	bottom = append(bottom, "", a.renderFooter(w).Paint(nil, 0))

	sections = append(sections, bottom...)
	a.sb.recordView(len(sections), len(sections)-liveLines)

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

func (a *app) pasteIntoOverlay(content string) {
	switch ov := a.ov.(type) {
	case *pickerOverlay:
		ov.filter.Insert(singleLinePaste(content))
		ov.sel = 0
		ov.selID = ""
	case *newSessionOverlay:
		if !ov.editingText {
			return
		}
		switch {
		case ov.editCustom:
			ov.customModel.Insert(singleLinePaste(content))
		case ov.field == 5:
			ov.name.Insert(singleLinePaste(content))
		case ov.field == 7:
			ov.prompt.Insert(content)
		}
	case *modelOverlay:
		if ov.editCustom {
			ov.custom.Insert(singleLinePaste(content))
		}
	case *listOverlay:
		if ov.input != nil {
			ov.input.editor.Insert(singleLinePaste(content))
		}
	}
}

// ---------------------------------------------------------------- primary-buffer flushing

// transcriptWidth leaves a 2-column right margin so Bubble Tea's primary-buffer
// insertAbove (which emits ESC[K after each line) never hits VT100 pending-wrap
// at the final column and erases the rightmost character.
func (a *app) transcriptWidth() int {
	return max(a.w-2, 28)
}

const maxAutoBackfillPages = 6

// maybeAutoBackfill fetches older transcript pages before the initial primary
// scrollback flush when a tool-heavy 128 KiB /sync page renders shorter than
// three viewports with tools folded (matching app.barad.io's underflow fill).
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

// flushCommitted prints newly settled immutable blocks ONCE into the terminal's
// native primary scrollback via tea.Println so native scroll, selection, and
// copy work seamlessly. Walking in chronological order and stopping at the first
// moving block preserves exact transcript ordering.
func (a *app) flushCommitted() tea.Cmd {
	if a.conv == nil || !a.conv.initialized || a.conv.backfilling || !a.sb.canFlush(a.inAltScreen()) {
		return nil
	}
	w := a.transcriptWidth()
	var lines []string
	if !a.sb.headerPrinted {
		a.sb.headerPrinted = true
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
		lines = append(lines, "", head.Paint(nil, 0))
		if a.conv.hasOlder {
			lines = append(lines, Line{S(ansi.Truncate("  (earlier history available — press PgUp to scroll back or /tools → o)", w, "…"), SFaint)}.Paint(nil, 0))
		}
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
		a.sb.committed[b.key] = true
	}
	if len(lines) == 0 {
		return nil
	}
	a.sb.flushedWidth = w
	return a.sb.queuePrint(lines)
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
	// Re-selecting the already-attached session (e.g. pressing Enter on it in /sessions):
	// keep the existing scrollback, flushed offset, and composer intact, and only
	// run an incremental sync so the header and history are never duplicated.
	if a.conv != nil && a.conv.id == s.SessionID {
		a.conv.session = s
		a.status.ackUserInput()
		a.updatePrefs(func(p *prefs.Prefs) {
			p.LastSession = s.SessionID
			p.Read([]wire.Session{s})
		})
		return tea.Batch(a.syncConv(a.conv), a.emitStatus(), a.resume.emit(a.conv), a.chrome.sync(a.conv))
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
	a.transcript = nil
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
	cmds := []tea.Cmd{a.syncConv(a.conv), a.emitStatus(), a.resume.emit(a.conv), a.chrome.sync(a.conv)}
	if prevID != "" {
		cmds = append(cmds, a.closeFilesCmd(prevID))
	}
	if prevID == "" && !a.sb.headerPrinted && !a.inAltScreen() && !a.sb.wasAlt {
		// Fresh direct launch (`barad <id>`): skip the premature clear + 35ms tick
		// and let the initial writeScrollbackRaw perform one single atomic clear+write.
		a.sb.needsClear = true
	} else if resetCmd := a.sb.scheduleReset(s.SessionID, a.inAltScreen()); resetCmd != nil {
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
	q := strings.TrimSpace(a.opts.SessionQuery)
	if q == "" {
		return wire.Session{}, false
	}
	for _, s := range all {
		if s.SessionID == q {
			return s, true
		}
	}
	ql := strings.ToLower(q)
	var exact, partial []wire.Session
	for _, s := range all {
		nl := strings.ToLower(sessionTitle(s))
		if nl == ql {
			exact = append(exact, s)
		} else if strings.Contains(nl, ql) {
			partial = append(partial, s)
		}
	}
	if len(exact) == 1 {
		return exact[0], true
	}
	if len(exact) == 0 && len(partial) == 1 {
		return partial[0], true
	}
	return wire.Session{}, false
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
	a.cancelRequestedOn = c.session.CurrentTurnID
	a.flash("Stopping active turn…", false)
	id := c.id
	return call(func(ctx context.Context) (struct{}, error) {
		return struct{}{}, a.api.Cancel(ctx, id)
	}, func(_ struct{}, err error) tea.Msg {
		return doneMsg{err: err, resync: true}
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
		LoginCommand: shell.ResolveLoginCommand(agentID, a.agents),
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
		return createdMsg{session: ns, err: err}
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
		if err != nil {
			return doneMsg{err: err}
		}
		_ = OpenURL(u)
		return doneMsg{say: "Opened " + last.name}
	})
}

func (a *app) cycleWork() tea.Cmd {
	next := (a.prefs.Work + 1) % 3
	a.updatePrefs(func(p *prefs.Prefs) { p.Work = next })
	a.flash("Tool output: "+next.String(), false)
	if a.conv != nil && a.conv.initialized {
		return a.sb.scheduleReset(a.conv.id, a.inAltScreen())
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
	if a.agentsLoading {
		return nil
	}
	a.agentsLoading = true
	return call(a.api.Agents, func(res *wire.AgentsResponse, err error) tea.Msg { return agentsMsg{res, err} })
}

func (a *app) loadProjects() tea.Cmd {
	if a.projectsLoading {
		return nil
	}
	a.projectsLoading = true
	return call(a.api.Projects, func(ps []wire.Project, err error) tea.Msg { return projectsMsg{ps, err} })
}

func (a *app) loadRepos() tea.Cmd {
	if a.reposLoading {
		return nil
	}
	a.reposLoading = true
	a.reposErr = ""
	return call(a.api.Repositories, func(rs []api.Repository, err error) tea.Msg { return reposMsg{rs, err} })
}

func (a *app) loadSessionRepos(id string) tea.Cmd {
	if a.sessionReposLoading[id] {
		return nil
	}
	a.sessionReposLoading[id] = true
	return call(func(ctx context.Context) ([]wire.SessionGitRepository, error) {
		return a.api.SessionRepositories(ctx, id)
	}, func(rs []wire.SessionGitRepository, err error) tea.Msg { return sessionReposMsg{id, rs, err} })
}

func (a *app) loadEnv(owner api.EnvironmentOwner) tea.Cmd {
	key := owner.Kind + "/" + owner.ID
	if a.envLoading[key] {
		return nil
	}
	a.envLoading[key] = true
	return call(func(ctx context.Context) (*wire.EnvironmentView, error) {
		return a.api.Environment(ctx, owner)
	}, func(v *wire.EnvironmentView, err error) tea.Msg {
		return envLoadedMsg{key: key, view: v, err: err}
	})
}

func (a *app) loadUsage() tea.Cmd {
	days := a.usageDays
	tz := sessionutil.TimeZone()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rep, err := a.api.Usage(ctx, days, tz)
		if err != nil {
			return usageMsg{err: err}
		}
		ws, err := a.api.WorkspaceUsage(ctx, days, tz)
		if err != nil {
			return usageMsg{err: err}
		}
		bal, _ := a.api.Billing(ctx)
		return usageMsg{report: rep, workspace: ws, balance: bal}
	}
}

func (a *app) loadBilling() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		bal, err := a.api.Billing(ctx)
		if err != nil {
			return billingMsg{err: err}
		}
		hist, _ := a.api.BillingHistory(ctx, "")
		var entries []wire.BillingEntry
		if hist != nil {
			entries = hist.Entries
		}
		return billingMsg{balance: bal, history: entries}
	}
}

func (a *app) loadAccountInfo() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		gh, err := a.api.GitHub(ctx)
		if err != nil {
			return accountInfoMsg{err: err}
		}
		id, _ := a.api.GitSettings(ctx)
		return accountInfoMsg{github: gh, identity: id}
	}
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
	a.toast, a.toastBad, a.toastAt = msg, bad, a.now
}
