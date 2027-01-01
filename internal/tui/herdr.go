package tui

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/internal/herdr"
	"github.com/barad-io/barad/internal/sessionutil"
)

// herdrState is the subset of pane + tab state pushed to Herdr when barad runs
// inside a Herdr pane (HERDR_ENV=1 + HERDR_PANE_ID).
type herdrState struct {
	sessionID    string
	projectID    string
	spaceTitle   string
	tabTitle     string
	agent        string
	displayAgent string
	state        string // idle | working | blocked
	message      string
	resumeArgs   []string
}

func (a herdrState) equal(b herdrState) bool {
	if a.sessionID != b.sessionID || a.projectID != b.projectID ||
		a.spaceTitle != b.spaceTitle || a.tabTitle != b.tabTitle ||
		a.agent != b.agent || a.displayAgent != b.displayAgent ||
		a.state != b.state || a.message != b.message ||
		len(a.resumeArgs) != len(b.resumeArgs) {
		return false
	}
	for i := range a.resumeArgs {
		if a.resumeArgs[i] != b.resumeArgs[i] {
			return false
		}
	}
	return true
}

type herdrCmd struct {
	state *herdrState
	clear bool
}

// herdrReporter reports live Barad pane status, cloud VM metadata, workspace
// and tab labels, and restart resume commands to Herdr via herdr.Client.
// Outside Herdr (HERDR_ENV != 1 or empty HERDR_PANE_ID) it is a zero-cost no-op.
type herdrReporter struct {
	enabled       bool
	singleSession bool
	workspaceID   string
	paneID        string
	tabID         string
	client        *herdr.Client

	mu               sync.Mutex
	hasLast          bool
	last             herdrState
	lastMetaSID      string
	lastMetaPID      string
	lastDisplayAgent string
	lastSpaceTitle   string
	lastTabTitle     string
	reportedAgent    string
	ch               chan herdrCmd
	stopCh           chan struct{}
	doneCh           chan struct{}
	closed           bool
}

func newHerdrReporter(singleSession bool) *herdrReporter {
	if strings.TrimSpace(os.Getenv("HERDR_ENV")) != "1" {
		return &herdrReporter{}
	}
	paneID := strings.TrimSpace(os.Getenv("HERDR_PANE_ID"))
	if paneID == "" {
		return &herdrReporter{}
	}
	hc, err := herdr.NewClient()
	if err != nil {
		return &herdrReporter{}
	}
	return newHerdrReporterWithClient(
		singleSession,
		strings.TrimSpace(os.Getenv("HERDR_WORKSPACE_ID")),
		paneID,
		strings.TrimSpace(os.Getenv("HERDR_TAB_ID")),
		hc,
	)
}

func newHerdrReporterWithRunner(singleSession bool, workspaceID, paneID, tabID string, run func(ctx context.Context, args ...string) error) *herdrReporter {
	return newHerdrReporterWithClient(singleSession, workspaceID, paneID, tabID, herdr.NewClientWithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		return nil, run(ctx, args...)
	}))
}

func newHerdrReporterWithClient(singleSession bool, workspaceID, paneID, tabID string, client *herdr.Client) *herdrReporter {
	r := &herdrReporter{
		enabled:       true,
		singleSession: singleSession,
		workspaceID:   workspaceID,
		paneID:        paneID,
		tabID:         tabID,
		client:        client,
		ch:            make(chan herdrCmd, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go r.loop()
	return r
}

// buildState maps Barad's conversation and computed OSC 7501 status into
// Herdr's pane agent lifecycle model (working | blocked | idle).
func (r *herdrReporter) buildState(c *conversation, projectName string, ps ansi.ProgramStatus) (herdrState, bool) {
	if c == nil || strings.TrimSpace(c.session.SessionID) == "" {
		return herdrState{}, false
	}
	sid := strings.TrimSpace(c.session.SessionID)
	if !herdr.ValidSessionIDArg(sid) {
		return herdrState{}, false
	}
	agentName := herdr.TabLabel(c.session)
	displayAgent := "cloud VM"
	if p := strings.TrimSpace(projectName); p != "" && !strings.EqualFold(p, "default") {
		displayAgent = "cloud VM · " + sanitizeRexLabel(p)
	}
	state := "idle"
	msg := ""
	switch ps.State {
	case ansi.ProgramStateWorking:
		state = "working"
		if m := strings.TrimSpace(ps.Message); m != "" {
			msg = sessionutil.SanitizeLabel(m, "Working", 256)
		}
	case ansi.ProgramStateBlocked, ansi.ProgramStateError:
		state = "blocked"
		if m := strings.TrimSpace(ps.Message); m != "" {
			msg = sessionutil.SanitizeLabel(m, "Blocked", 256)
		}
	}
	resume := []string{"barad", sid}
	if r.singleSession {
		resume = []string{"barad", "--single", sid}
	}
	return herdrState{
		sessionID:    sid,
		projectID:    sessionutil.ProjectOf(c.session),
		spaceTitle:   herdr.SpaceLabel(c.session),
		tabTitle:     agentName,
		agent:        agentName,
		displayAgent: displayAgent,
		state:        state,
		message:      msg,
		resumeArgs:   resume,
	}, true
}

func (r *herdrReporter) enqueue(cmd herdrCmd) {
	select {
	case r.ch <- cmd:
	default:
		select {
		case <-r.ch:
		default:
		}
		select {
		case r.ch <- cmd:
		default:
		}
	}
}

// sync queues the latest state for the background reporter without blocking the TUI.
func (r *herdrReporter) sync(c *conversation, projectName string, ps ansi.ProgramStatus) {
	if r == nil || !r.enabled {
		return
	}
	st, ok := r.buildState(c, projectName, ps)
	if !ok {
		return
	}
	r.mu.Lock()
	if r.closed || (r.hasLast && r.last.equal(st)) {
		r.mu.Unlock()
		return
	}
	r.last = st
	r.hasLast = true
	r.mu.Unlock()

	r.enqueue(herdrCmd{state: &st})
}

func (r *herdrReporter) loop() {
	defer close(r.doneCh)
	for {
		select {
		case <-r.stopCh:
			return
		case cmd := <-r.ch:
			if cmd.clear {
				r.releaseAndClear(2 * time.Second)
			} else if cmd.state != nil {
				r.deliver(*cmd.state)
			}
		}
	}
}

func (r *herdrReporter) deliver(st herdrState) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	r.mu.Lock()
	prevAgent := r.reportedAgent
	r.mu.Unlock()
	if prevAgent != "" && prevAgent != st.agent {
		_ = r.client.ReleaseAgent(ctx, r.paneID, prevAgent)
	}

	if err := r.client.ReportAgent(ctx, r.paneID, st.agent, st.state, st.sessionID, st.message, st.resumeArgs); err == nil {
		r.mu.Lock()
		r.reportedAgent = st.agent
		r.mu.Unlock()
	}

	r.mu.Lock()
	needMeta := r.lastMetaSID != st.sessionID || r.lastMetaPID != st.projectID || r.lastDisplayAgent != st.displayAgent
	needSpaceRename := r.singleSession && r.workspaceID != "" && st.spaceTitle != "" && r.lastSpaceTitle != st.spaceTitle
	needTabRename := r.singleSession && r.tabID != "" && st.tabTitle != "" && r.lastTabTitle != st.tabTitle
	r.mu.Unlock()

	if needMeta {
		if err := r.client.ReportPaneMetadata(ctx, r.paneID, st.sessionID, st.projectID, st.displayAgent); err == nil {
			r.mu.Lock()
			r.lastMetaSID = st.sessionID
			r.lastMetaPID = st.projectID
			r.lastDisplayAgent = st.displayAgent
			r.mu.Unlock()
		}
	}
	if needSpaceRename {
		if err := r.client.RenameWorkspace(ctx, r.workspaceID, st.spaceTitle); err == nil {
			r.mu.Lock()
			r.lastSpaceTitle = st.spaceTitle
			r.mu.Unlock()
		}
	}
	if needTabRename {
		if err := r.client.RenameTab(ctx, r.tabID, st.tabTitle); err == nil {
			r.mu.Lock()
			r.lastTabTitle = st.tabTitle
			r.mu.Unlock()
		}
	}
}

func (r *herdrReporter) releaseAndClear(timeout time.Duration) {
	r.mu.Lock()
	agent := r.reportedAgent
	hadMeta := r.lastMetaSID != "" || r.lastMetaPID != "" || r.lastDisplayAgent != ""
	r.reportedAgent = ""
	r.lastMetaSID = ""
	r.lastMetaPID = ""
	r.lastDisplayAgent = ""
	r.lastSpaceTitle = ""
	r.lastTabTitle = ""
	r.mu.Unlock()

	if agent == "" && !hadMeta {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if agent != "" {
		_ = r.client.ReleaseAgent(ctx, r.paneID, agent)
	}
	if hadMeta {
		_ = r.client.ClearPaneMetadata(ctx, r.paneID)
	}
}

// clear releases Herdr pane agent authority serialized through the worker loop
// (used when detaching from a session back to the picker).
func (r *herdrReporter) clear() {
	if r == nil || !r.enabled {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.hasLast = false
	r.last = herdrState{}
	r.mu.Unlock()

	r.enqueue(herdrCmd{clear: true})
}

// close stops the background worker and synchronously releases Herdr pane
// authority on exit so Herdr clears the sidebar immediately.
func (r *herdrReporter) close() {
	if r == nil || !r.enabled {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.stopCh)
	r.mu.Unlock()

	<-r.doneCh
	r.releaseAndClear(1500 * time.Millisecond)
}
