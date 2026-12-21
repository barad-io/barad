package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

type scrollbackPhase int

const (
	sbReady scrollbackPhase = iota
	sbExitingAlt
	sbClearing
	sbShrinking
)

// scrollbackState coordinates primary-buffer tea.Println commits with alt-screen
// transitions, full scrollback clears (session switch / Ctrl+T redraw), and
// 1-frame viewport shrinks so Bubble Tea's inline renderer never duplicates
// lines or leaves blank rows below the composer.
type scrollbackState struct {
	phase           scrollbackPhase
	wasAlt          bool
	clearAfterAlt   bool
	clearSessionID  string
	gen             uint64
	lastViewLines   int
	lastChromeLines int
	pending         []string
	committed       map[string]bool
	headerPrinted   bool
	flushedWidth    int
}

func newScrollbackState() scrollbackState {
	return scrollbackState{committed: map[string]bool{}}
}

func (sb *scrollbackState) canFlush(inAlt bool) bool {
	return !inAlt && sb.phase != sbExitingAlt && sb.phase != sbClearing
}

func (sb *scrollbackState) isClearing() bool {
	return sb.phase == sbClearing
}

func (sb *scrollbackState) recordView(totalLines, chromeLines int) {
	sb.lastViewLines = totalLines
	sb.lastChromeLines = chromeLines
}

func (sb *scrollbackState) clearPending() {
	sb.pending = nil
	if sb.phase == sbShrinking {
		sb.phase = sbReady
	}
}

// scheduleReset invalidates committed primary-scrollback blocks and schedules a
// clean terminal scrollback wipe + re-flush (immediately if on primary buffer,
// or right after exiting alt-screen if currently inside an overlay/pager).
func (sb *scrollbackState) scheduleReset(sid string, inAlt bool) tea.Cmd {
	sb.committed = map[string]bool{}
	sb.headerPrinted = false
	sb.flushedWidth = 0
	sb.pending = nil
	sb.gen++
	if inAlt || sb.wasAlt {
		sb.clearAfterAlt = true
		sb.clearSessionID = sid
		if !inAlt && sb.phase == sbShrinking {
			sb.phase = sbReady
		}
		return nil
	}
	sb.phase = sbClearing
	gen := sb.gen
	return tea.Sequence(
		clearTerminalScrollback(),
		tea.Tick(35*time.Millisecond, func(time.Time) tea.Msg {
			return scrollbackClearedMsg{id: sid, gen: gen}
		}),
	)
}

// onAltExit waits one FPS frame after leaving alt-screen before writing to or
// clearing the primary buffer.
func (sb *scrollbackState) onAltExit(currentSID string) tea.Cmd {
	sb.phase = sbExitingAlt
	sb.gen++
	gen := sb.gen
	clearAfter := sb.clearAfterAlt
	sid := sb.clearSessionID
	if sid == "" {
		sid = currentSID
	}
	sb.clearAfterAlt = false
	sb.clearSessionID = ""
	return tea.Tick(25*time.Millisecond, func(time.Time) tea.Msg {
		return altExitedMsg{gen: gen, sessionID: sid, clearScrollback: clearAfter}
	})
}

func (sb *scrollbackState) onAltExited(msg altExitedMsg, currentSID string, termH int) (shouldFlush bool, cmd tea.Cmd) {
	if msg.gen != sb.gen {
		return false, nil
	}
	if msg.clearScrollback {
		if currentSID != "" && (msg.sessionID == "" || currentSID == msg.sessionID) {
			sb.phase = sbClearing
			sb.gen++
			gen := sb.gen
			return false, tea.Sequence(
				clearTerminalScrollback(),
				tea.Tick(35*time.Millisecond, func(time.Time) tea.Msg {
					return scrollbackClearedMsg{id: currentSID, gen: gen}
				}),
			)
		}
		sb.phase = sbReady
		return false, nil
	}
	if len(sb.pending) > 0 {
		sb.phase = sbShrinking
		sb.gen++
		gen := sb.gen
		return false, tea.Sequence(
			tea.ClearScreen,
			tea.Tick(20*time.Millisecond, func(time.Time) tea.Msg {
				return flushPendingMsg{gen: gen}
			}),
		)
	}
	sb.phase = sbReady
	return true, nil
}

func (sb *scrollbackState) onCleared(msg scrollbackClearedMsg, currentSID string) bool {
	if msg.gen != sb.gen {
		return false
	}
	sb.phase = sbReady
	return currentSID != "" && currentSID == msg.id
}

// queuePrint stages lines to emit directly into the terminal's primary
// scrollback using plain CRLF writes (avoiding Bubble Tea v2's CSI IL
// insertAbove, which breaks native scrollback in foot/Alacritty).
//
// While sb.phase == sbShrinking, View() returns an empty inline frame so
// Bubble Tea erases the bottom composer cleanly and parks the cursor at (0, 0)
// of the inline region before flushPendingMsg streams the lines out.
func (sb *scrollbackState) queuePrint(lines []string, termH int) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	sb.pending = append(sb.pending, lines...)
	sb.phase = sbShrinking
	sb.gen++
	gen := sb.gen
	return tea.Sequence(
		tea.ClearScreen,
		tea.Tick(20*time.Millisecond, func(time.Time) tea.Msg {
			return flushPendingMsg{gen: gen}
		}),
	)
}

func (sb *scrollbackState) onFlushPending(msg flushPendingMsg, inAlt bool, termH int) tea.Cmd {
	if msg.gen != sb.gen || len(sb.pending) == 0 || inAlt || sb.phase != sbShrinking {
		return nil
	}
	sb.phase = sbReady
	return sb.drain(termH)
}

func (sb *scrollbackState) drain(termH int) tea.Cmd {
	lines := sb.pending
	sb.pending = nil
	if len(lines) == 0 {
		return nil
	}
	return writeScrollbackRaw(lines)
}

// writeScrollbackRaw writes immutable lines straight to the primary terminal
// buffer using plain CRLF inside synchronized output (DECSET 2026) with zero
// CSI IL (InsertLine), so native scrollback and mouse wheel work identically
// across foot, Alacritty, Ghostty, Kitty, iTerm2, Rex, and tmux.
func writeScrollbackRaw(lines []string) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("\x1b[?2026h\r\x1b[J")
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString("\x1b[K\r\n")
	}
	b.WriteString("\x1b[?2026l")
	return tea.Sequence(
		tea.Raw(b.String()),
		tea.ClearScreen,
	)
}

// clearTerminalScrollback erases both the visible screen (CSI 2 J) and the
// terminal scrollback buffer (CSI 3 J), homes the cursor (CSI H), and resets
// Bubble Tea's renderer state so switching sessions or redrawing starts clean.
func clearTerminalScrollback() tea.Cmd {
	return tea.Sequence(
		tea.Raw("\x1b[2J\x1b[3J\x1b[H"),
		tea.ClearScreen,
	)
}
