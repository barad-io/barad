package tui

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"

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

// herdrReporter reports live Barad pane status, cloud VM metadata, workspace
// and tab labels, and restart resume commands to Herdr using Herdr's native
// agent-reporting CLI. Outside Herdr (HERDR_ENV != 1 or empty HERDR_PANE_ID)
// it is a zero-cost no-op.
type herdrReporter struct {
	enabled       bool
	singleSession bool
	workspaceID   string
	paneID        string
	tabID         string
	run           func(ctx context.Context, args ...string) error

	mu               sync.Mutex
	seq              int64
	hasLast          bool
	last             herdrState
	lastMetaSID      string
	lastMetaPID      string
	lastDisplayAgent string
	lastSpaceTitle   string
	lastTabTitle     string
	reportedAgent    string
	ch               chan herdrState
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
	bin := findHerdrBinary()
	if bin == "" {
		return &herdrReporter{}
	}
	return newHerdrReporterWithRunner(
		singleSession,
		strings.TrimSpace(os.Getenv("HERDR_WORKSPACE_ID")),
		paneID,
		strings.TrimSpace(os.Getenv("HERDR_TAB_ID")),
		func(ctx context.Context, args ...string) error {
			return exec.CommandContext(ctx, bin, args...).Run()
		},
	)
}

func newHerdrReporterWithRunner(singleSession bool, workspaceID, paneID, tabID string, run func(ctx context.Context, args ...string) error) *herdrReporter {
	r := &herdrReporter{
		enabled:       true,
		singleSession: singleSession,
		workspaceID:   workspaceID,
		paneID:        paneID,
		tabID:         tabID,
		run:           run,
		seq:           time.Now().UnixMicro(),
		ch:            make(chan herdrState, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go r.loop()
	return r
}

func findHerdrBinary() string {
	if p := strings.TrimSpace(os.Getenv("HERDR_BIN_PATH")); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	bin, err := exec.LookPath("herdr")
	if err != nil {
		return ""
	}
	return bin
}

func (r *herdrReporter) nextSeq() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UnixMicro()
	if now <= r.seq {
		r.seq++
	} else {
		r.seq = now
	}
	return r.seq
}

// buildState maps Barad's conversation and computed OSC 7501 status into
// Herdr's pane agent lifecycle model (working | blocked | idle).
func (r *herdrReporter) buildState(c *conversation, projectName string, ps ansi.ProgramStatus) (herdrState, bool) {
	if c == nil || strings.TrimSpace(c.session.SessionID) == "" {
		return herdrState{}, false
	}
	sid := strings.TrimSpace(c.session.SessionID)
	agentName := strings.TrimSpace(c.session.HarnessID())
	if agentName == "" {
		agentName = "barad"
	}
	displayAgent := "cloud VM"
	if p := strings.TrimSpace(projectName); p != "" && !strings.EqualFold(p, "default") {
		displayAgent = "cloud VM · " + sanitizeRexLabel(p)
	}
	state := "idle"
	msg := ""
	switch ps.State {
	case ansi.ProgramStateWorking:
		state = "working"
		msg = strings.TrimSpace(ps.Message)
	case ansi.ProgramStateBlocked, ansi.ProgramStateError:
		state = "blocked"
		msg = strings.TrimSpace(ps.Message)
	default:
		state = "idle"
	}
	resume := []string{"barad", sid}
	if r.singleSession {
		resume = []string{"barad", "--single", sid}
	}
	return herdrState{
		sessionID:    sid,
		projectID:    sessionutil.ProjectOf(c.session),
		spaceTitle:   "☁  " + sanitizeRexLabel(sessionTitle(c.session)),
		tabTitle:     sanitizeRexLabel(agentName),
		agent:        agentName,
		displayAgent: displayAgent,
		state:        state,
		message:      msg,
		resumeArgs:   resume,
	}, true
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

	// Latest-wins 1-slot buffer: drop any superseded queued update.
	select {
	case r.ch <- st:
	default:
		select {
		case <-r.ch:
		default:
		}
		select {
		case r.ch <- st:
		default:
		}
	}
}

func (r *herdrReporter) loop() {
	defer close(r.doneCh)
	for {
		select {
		case <-r.stopCh:
			return
		case st := <-r.ch:
			r.deliver(st)
		}
	}
}

func (r *herdrReporter) deliver(st herdrState) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	args := []string{
		"pane", "report-agent", r.paneID,
		"--source", "barad",
		"--agent", st.agent,
		"--state", st.state,
		"--seq", strconv.FormatInt(r.nextSeq(), 10),
		"--agent-session-id", st.sessionID,
	}
	if st.message != "" {
		args = append(args, "--message", st.message)
	}
	if len(st.resumeArgs) > 0 {
		args = append(args, "--")
		args = append(args, st.resumeArgs...)
	}
	if err := r.run(ctx, args...); err == nil {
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
		metaArgs := []string{
			"pane", "report-metadata", r.paneID,
			"--source", "barad",
			"--display-agent", st.displayAgent,
			"--token", "barad_session_id=" + st.sessionID,
			"--token", "barad_project_id=" + st.projectID,
			"--seq", strconv.FormatInt(r.nextSeq(), 10),
		}
		if err := r.run(ctx, metaArgs...); err == nil {
			r.mu.Lock()
			r.lastMetaSID = st.sessionID
			r.lastMetaPID = st.projectID
			r.lastDisplayAgent = st.displayAgent
			r.mu.Unlock()
		}
	}
	if needSpaceRename {
		if err := r.run(ctx, "workspace", "rename", r.workspaceID, st.spaceTitle); err == nil {
			r.mu.Lock()
			r.lastSpaceTitle = st.spaceTitle
			r.mu.Unlock()
		}
	}
	if needTabRename {
		if err := r.run(ctx, "tab", "rename", r.tabID, st.tabTitle); err == nil {
			r.mu.Lock()
			r.lastTabTitle = st.tabTitle
			r.mu.Unlock()
		}
	}
}

// clear releases Herdr pane agent authority without tearing down the reporter
// (used when detaching from a session back to the picker).
func (r *herdrReporter) clear() {
	if r == nil || !r.enabled {
		return
	}
	r.mu.Lock()
	agent := r.reportedAgent
	hadMeta := r.lastMetaSID != "" || r.lastMetaPID != "" || r.lastDisplayAgent != ""
	r.hasLast = false
	r.last = herdrState{}
	r.lastMetaSID = ""
	r.lastMetaPID = ""
	r.lastDisplayAgent = ""
	r.reportedAgent = ""
	r.mu.Unlock()

	if agent == "" && !hadMeta {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if agent != "" {
			_ = r.run(ctx, "pane", "release-agent", r.paneID, "--source", "barad", "--agent", agent, "--seq", strconv.FormatInt(r.nextSeq(), 10))
		}
		if hadMeta {
			_ = r.run(ctx, "pane", "report-metadata", r.paneID, "--source", "barad", "--clear-display-agent", "--clear-token", "barad_session_id", "--clear-token", "barad_project_id", "--seq", strconv.FormatInt(r.nextSeq(), 10))
		}
	}()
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

	r.mu.Lock()
	agent := r.reportedAgent
	hadMeta := r.lastMetaSID != "" || r.lastMetaPID != "" || r.lastDisplayAgent != ""
	r.reportedAgent = ""
	r.lastMetaSID = ""
	r.lastMetaPID = ""
	r.lastDisplayAgent = ""
	r.mu.Unlock()

	if agent == "" && !hadMeta {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if agent != "" {
		_ = r.run(ctx, "pane", "release-agent", r.paneID, "--source", "barad", "--agent", agent, "--seq", strconv.FormatInt(r.nextSeq(), 10))
	}
	if hadMeta {
		_ = r.run(ctx, "pane", "report-metadata", r.paneID, "--source", "barad", "--clear-display-agent", "--clear-token", "barad_session_id", "--clear-token", "barad_project_id", "--seq", strconv.FormatInt(r.nextSeq(), 10))
	}
}
