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

// sbSettleMsg is the single timer message emitted after any alt-screen exit,
// scrollback clear, or 1-frame cursor-parking shrink finishes settling.
type sbSettleMsg struct{ gen uint64 }

// scrollbackState coordinates primary-buffer raw CRLF commits with alt-screen
// transitions, atomic scrollback clears (session switch / Ctrl+T / resize
// redraw), and 1-frame cursor-parking shrinks so Bubble Tea's inline renderer
// never emits CSI IL (which breaks scrollback in foot/Alacritty) and never
// diverges between committed block state and what was actually written.
type scrollbackState struct {
	phase         scrollbackPhase
	wasAlt        bool
	clearAfterAlt bool
	needsClear    bool
	gen           uint64
	lastViewLines int
	committed     map[string]bool
	headerPrinted bool
	flushedWidth  int
	adHoc         []string // rare non-block lines (e.g. published share link)
}

func newScrollbackState() scrollbackState {
	return scrollbackState{committed: map[string]bool{}}
}

func (sb *scrollbackState) isClearing() bool { return sb.phase == sbClearing }

func (sb *scrollbackState) recordView(totalLines int) {
	sb.lastViewLines = totalLines
}

func (sb *scrollbackState) startClear() tea.Cmd {
	sb.phase = sbClearing
	sb.needsClear = false
	sb.clearAfterAlt = false
	sb.gen++
	gen := sb.gen
	return tea.Sequence(
		clearTerminalScrollback(),
		tea.Tick(scrollbackClearSettle, func(time.Time) tea.Msg {
			return sbSettleMsg{gen: gen}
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
			return sbSettleMsg{gen: gen}
		}),
	)
}

// scheduleReset invalidates committed primary-scrollback blocks and schedules a
// clean terminal scrollback wipe + re-flush (immediately if on primary buffer,
// or right after exiting alt-screen if currently inside an overlay/pager).
func (sb *scrollbackState) scheduleReset(inAlt bool) tea.Cmd {
	sb.committed = map[string]bool{}
	sb.headerPrinted = false
	sb.flushedWidth = 0
	sb.adHoc = nil
	sb.needsClear = false
	if inAlt || sb.wasAlt {
		sb.gen++
		sb.clearAfterAlt = true
		if !inAlt && sb.phase == sbShrinking {
			sb.phase = sbReady
		}
		return nil
	}
	return sb.startClear()
}

// onAltExit waits one FPS frame after leaving alt-screen before writing to or
// clearing the primary buffer.
func (sb *scrollbackState) onAltExit() tea.Cmd {
	sb.phase = sbExitingAlt
	sb.gen++
	gen := sb.gen
	return tea.Tick(scrollbackAltExitSettle, func(time.Time) tea.Msg {
		return sbSettleMsg{gen: gen}
	})
}

// onSettle advances out of any settling phase when gen matches.
func (sb *scrollbackState) onSettle(gen uint64, inAlt bool) bool {
	if gen != sb.gen {
		return false
	}
	if !inAlt && (sb.phase == sbShrinking || sb.phase == sbClearing) {
		sb.lastViewLines = 1
	}
	sb.phase = sbReady
	return true
}

func (sb *scrollbackState) queueAdHoc(lines []string) {
	sb.adHoc = append(sb.adHoc, lines...)
}

func (sb *scrollbackState) emit(lines []string) tea.Cmd {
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
