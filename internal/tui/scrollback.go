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

	scrollbackClearSettle   = 35 * time.Millisecond
	scrollbackAltExitSettle = 25 * time.Millisecond
	scrollbackShrinkSettle  = 20 * time.Millisecond
)

// scrollbackState coordinates primary-buffer raw CRLF commits with alt-screen
// transitions, atomic scrollback clears (session switch / Ctrl+T / resize
// redraw), and 1-frame cursor-parking shrinks so Bubble Tea's inline renderer
// never emits CSI IL (which breaks scrollback in foot/Alacritty), never leaks
// loading lines into scrollback, and never flashes blank frames on open.
type scrollbackState struct {
	phase           scrollbackPhase
	wasAlt          bool
	clearAfterAlt   bool
	clearSessionID  string
	needsClear      bool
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

func (sb *scrollbackState) startClear(sid string) tea.Cmd {
	sb.phase = sbClearing
	sb.needsClear = false
	sb.gen++
	gen := sb.gen
	return tea.Sequence(
		clearTerminalScrollback(),
		tea.Tick(scrollbackClearSettle, func(time.Time) tea.Msg {
			return scrollbackClearedMsg{id: sid, gen: gen}
		}),
	)
}

func (sb *scrollbackState) startShrink() tea.Cmd {
	sb.phase = sbShrinking
	sb.gen++
	gen := sb.gen
	return tea.Sequence(
		tea.ClearScreen,
		tea.Tick(scrollbackShrinkSettle, func(time.Time) tea.Msg {
			return flushPendingMsg{gen: gen}
		}),
	)
}

// scheduleReset invalidates committed primary-scrollback blocks and schedules a
// clean terminal scrollback wipe + re-flush (immediately if on primary buffer,
// or right after exiting alt-screen if currently inside an overlay/pager).
func (sb *scrollbackState) scheduleReset(sid string, inAlt bool) tea.Cmd {
	sb.committed = map[string]bool{}
	sb.headerPrinted = false
	sb.flushedWidth = 0
	sb.pending = nil
	sb.needsClear = false
	if inAlt || sb.wasAlt {
		sb.gen++
		sb.clearAfterAlt = true
		sb.clearSessionID = sid
		if !inAlt && sb.phase == sbShrinking {
			sb.phase = sbReady
		}
		return nil
	}
	return sb.startClear(sid)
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
	return tea.Tick(scrollbackAltExitSettle, func(time.Time) tea.Msg {
		return altExitedMsg{gen: gen, sessionID: sid, clearScrollback: clearAfter}
	})
}

func (sb *scrollbackState) onAltExited(msg altExitedMsg, currentSID string, termH int) (shouldFlush bool, cmd tea.Cmd) {
	if msg.gen != sb.gen {
		return false, nil
	}
	if msg.clearScrollback {
		if currentSID != "" && (msg.sessionID == "" || currentSID == msg.sessionID) {
			return false, sb.startClear(currentSID)
		}
		sb.phase = sbReady
		return false, nil
	}
	if len(sb.pending) > 0 {
		if sb.lastViewLines <= 1 {
			sb.phase = sbReady
			return false, sb.drain(termH)
		}
		return false, sb.startShrink()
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

// queuePrint emits lines directly into the terminal's primary scrollback using
// plain CRLF writes (zero CSI IL).
//
// When the previous inline View() was <= 1 line tall, Bubble Tea's relative
// cursor y is already 0, so lines stream immediately in one atomic DECSET 2026
// frame with zero blank-frame flicker. Otherwise, collapse the inline frame to
// 1 line for one tick so Bubble Tea parks y at 0 before streaming; bursts
// arriving while already shrinking coalesce into the same flush rather than
// resetting the timer.
func (sb *scrollbackState) queuePrint(lines []string, termH int) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	if sb.phase == sbReady && len(sb.pending) == 0 && sb.lastViewLines <= 1 {
		clearFirst := sb.needsClear
		sb.needsClear = false
		return writeScrollbackRaw(lines, clearFirst)
	}
	sb.pending = append(sb.pending, lines...)
	if sb.phase == sbShrinking {
		return nil
	}
	return sb.startShrink()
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
	clearFirst := sb.needsClear
	sb.needsClear = false
	return writeScrollbackRaw(lines, clearFirst)
}

// writeScrollbackRaw writes immutable lines straight to the primary terminal
// buffer using plain CRLF inside synchronized output (DECSET 2026) with zero
// CSI IL (InsertLine), so native scrollback and mouse wheel work identically
// across foot, Alacritty, Ghostty, Kitty, iTerm2, Rex, and tmux.
func writeScrollbackRaw(lines []string, clearFirst bool) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	var b strings.Builder
	if clearFirst {
		b.WriteString("\x1b[?2026h\x1b[2J\x1b[3J\x1b[H")
	} else {
		b.WriteString("\x1b[?2026h\r\x1b[J")
	}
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
