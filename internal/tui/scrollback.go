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
	sb.phase = sbReady
	if len(sb.pending) > 0 {
		return false, sb.drain(termH)
	}
	return true, nil
}

func (sb *scrollbackState) onCleared(msg scrollbackClearedMsg, currentSID string) bool {
	if msg.gen != sb.gen {
		return false
	}
	sb.phase = sbReady
	return currentSID != "" && currentSID == msg.id
}

// queuePrint emits lines to Bubble Tea's primary scrollback. When the previous
// primary View() rendered live transcript lines above the bottom chrome, defer
// by one FPS frame so Bubble Tea shrinks its cellbuf height before insertAbove.
func (sb *scrollbackState) queuePrint(lines []string, termH int) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	hasLiveAboveChrome := sb.lastChromeLines > 0 && sb.lastViewLines > sb.lastChromeLines
	if sb.phase == sbShrinking || len(sb.pending) > 0 || hasLiveAboveChrome {
		sb.pending = append(sb.pending, lines...)
		sb.phase = sbShrinking
		sb.gen++
		gen := sb.gen
		return tea.Tick(25*time.Millisecond, func(time.Time) tea.Msg {
			return flushPendingMsg{gen: gen}
		})
	}
	return printlnChunked(lines, termH)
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
	return printlnChunked(lines, termH)
}

// printlnChunked emits lines to Bubble Tea v2's primary scrollback in small
// chunks so cursedRenderer.insertAbove never exceeds the viewport height and
// always keeps the bottom composer + footer anchored cleanly in view.
func printlnChunked(lines []string, termH int) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	chunk := max(1, min(6, (termH-6)/2))
	if len(lines) <= chunk {
		return tea.Println(strings.Join(lines, "\n"))
	}
	cmds := make([]tea.Cmd, 0, (len(lines)+chunk-1)/chunk)
	for i := 0; i < len(lines); i += chunk {
		end := min(len(lines), i+chunk)
		cmds = append(cmds, tea.Println(strings.Join(lines[i:end], "\n")))
	}
	return tea.Sequence(cmds...)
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
