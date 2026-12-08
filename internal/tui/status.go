package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/barad-io/barad/wire"
)

// statusTracker emits Rex Program Status Protocol (OSC 7501) sequences strictly
// for the currently attached session in this terminal pane. Each pane reports
// its own attached session independently so side-by-side Rex tabs/splits show
// exact per-pane status without colliding.
type statusTracker struct {
	lastSeq    string
	lastID     string
	doneTurnID string // turn whose completion triggered state=done; cleared on next keypress
}

// programStatusID formats a Barad session ID into a valid OSC 7501 record ID
// ("/"-separated segments matching [A-Za-z0-9_.+-]{1,32}). Short IDs like
// "ses_checkout" pass through unchanged; 40-char production IDs like
// "session-<32hex>" split cleanly at the prefix boundary so consumers can
// recover the exact session ID by stripping "/".
func programStatusID(sessionID string) string {
	var clean strings.Builder
	for i := 0; i < len(sessionID); i++ {
		b := sessionID[i]
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') ||
			b == '_' || b == '.' || b == '+' || b == '-' {
			clean.WriteByte(b)
		}
	}
	s := clean.String()
	if len(s) <= 32 {
		return s
	}
	if strings.HasPrefix(s, "session-") && len(s)-len("session-") <= 32 {
		return "session-/" + s[len("session-"):]
	}
	var parts []string
	for len(s) > 0 {
		n := min(32, len(s))
		parts = append(parts, s[:n])
		s = s[n:]
	}
	return strings.Join(parts, "/")
}

// compute derives the OSC 7501 ProgramStatus for the currently attached session.
func (st *statusTracker) compute(c *conversation) ansi.ProgramStatus {
	if c == nil {
		return ansi.ProgramStatus{
			State: ansi.ProgramStateIdle,
			App:   "barad",
			Title: "barad",
		}
	}
	s := c.session
	id := programStatusID(s.SessionID)
	title := sessionTitle(s)
	if len(title) > 64 {
		title = title[:64]
	}

	switch {
	case s.MachineStatus == wire.MachineStatusBroken:
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateError,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Machine error",
		}
	case s.CurrentTurnID != "":
		msg := "Working"
		if t, ok := c.turns[s.CurrentTurnID]; ok {
			if t.Status == wire.TurnStatusCompacting {
				msg = "Compacting context"
			} else if t.Origin == wire.TurnOriginAutonomous {
				msg = "Working in background"
			}
		}
		if s.MachineStatus == wire.MachineStatusHydrating {
			msg = "Waking workspace"
		}
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateWorking,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: msg,
		}
	case s.HasBackgroundTasks():
		msg := bgTaskLabel(s.ActiveBackgroundTasks)
		if detail := bgTasksDetail(s.BackgroundTasks, s.ActiveBackgroundTasks); detail != "" {
			msg += " · " + detail
		}
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateWorking,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: msg,
		}
	case s.AuthRequired():
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateBlocked,
			Kind:    ansi.ProgramStatusKindAuth,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Sign-in required (" + harnessLabel(s.HarnessID()) + ")",
		}
	case s.MachineStatus == wire.MachineStatusHydrating:
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateWorking,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Waking workspace",
		}
	case s.PendingTurn || len(c.pending) > 0 || len(c.sending) > 0:
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateWorking,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Starting turn",
		}
	case s.LatestTerminalTurnID != "" && s.LatestTerminalTurnStatus == wire.TurnStatusFailed:
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateError,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Turn failed",
		}
	}

	if _, hasProposal := c.openProposal(); hasProposal {
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateBlocked,
			Kind:    ansi.ProgramStatusKindPermission,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Session proposal waiting",
		}
	}

	if st.doneTurnID != "" && s.LatestTerminalTurnID == st.doneTurnID && s.LatestTerminalTurnStatus == wire.TurnStatusCompleted {
		return ansi.ProgramStatus{
			State:   ansi.ProgramStateDone,
			ID:      id,
			App:     "barad",
			Title:   title,
			Message: "Turn completed",
		}
	}

	return ansi.ProgramStatus{
		State: ansi.ProgramStateIdle,
		ID:    id,
		App:   "barad",
		Title: title,
	}
}

// markTurnCompleted marks turnID as newly completed so OSC 7501 reports state=done
// until the user interacts with this pane.
func (st *statusTracker) markTurnCompleted(turnID string) {
	if turnID != "" {
		st.doneTurnID = turnID
	}
}

// ackUserInput clears the transient "done" state back to "idle".
func (st *statusTracker) ackUserInput() {
	st.doneTurnID = ""
}

// emit returns a tea.Raw command if the OSC 7501 sequence changed since the last emission.
// When switching to a different session ID, the previous session's record is cleared first.
func (st *statusTracker) emit(c *conversation) tea.Cmd {
	ps := st.compute(c)
	seq := ansi.SetProgramStatus(ps)
	if seq == "" || seq == st.lastSeq {
		return nil
	}
	out := seq
	if st.lastID != "" && st.lastID != ps.ID {
		if clearOld := ansi.SetProgramStatus(ansi.ProgramStatus{State: ansi.ProgramStateClear, ID: st.lastID}); clearOld != "" {
			out = clearOld + seq
		}
	}
	st.lastSeq = seq
	st.lastID = ps.ID
	return tea.Raw(out)
}

// clear emits OSC 7501 clear on exit or detach.
func (st *statusTracker) clear() tea.Cmd {
	st.lastSeq = ""
	st.lastID = ""
	st.doneTurnID = ""
	return tea.Raw(ansi.ClearProgramStatus)
}

func sessionTitle(s wire.Session) string {
	if n := strings.TrimSpace(s.Name); n != "" {
		return n
	}
	if s.SessionID != "" {
		return s.SessionID
	}
	return "Untitled session"
}
